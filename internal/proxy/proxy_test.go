package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMihomo 是 mihomo 控制口的假实现：组切换会改变「当前节点」。
type fakeMihomo struct {
	mu       sync.Mutex
	current  string
	groups   map[string][]string
	switched int
}

func (f *fakeMihomo) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"version": "v1.19.36", "meta": "true"})
	})
	mux.HandleFunc("/proxies", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		proxies := map[string]any{
			"DIRECT": map[string]any{"type": "Direct"},
			"REJECT": map[string]any{"type": "Reject"},
		}
		for name, members := range f.groups {
			proxies[name] = map[string]any{"type": "Selector", "now": f.current, "all": members}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"proxies": proxies})
	})
	mux.HandleFunc("/proxies/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		name := strings.TrimPrefix(r.URL.Path, "/proxies/")
		if r.Method == http.MethodPut {
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			ok := false
			for _, m := range f.groups[name] {
				if m == body.Name {
					ok = true
				}
			}
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "Selector update error: proxy not exist"})
				return
			}
			f.current = body.Name
			f.switched++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		members, ok := f.groups[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Resource not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "Selector", "now": f.current, "all": members})
	})
	mux.HandleFunc("/providers/proxies", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"providers": map[string]any{
			"sub": map[string]any{"type": "Proxy", "vehicleType": "HTTP", "updatedAt": "2026-12-30T00:00:00Z", "proxies": []any{1, 2}},
		}})
	})
	mux.HandleFunc("/configs", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"mode": "rule", "mixed-port": 7890, "allow-lan": false})
	})
	return mux
}

func TestClientBasics(t *testing.T) {
	f := &fakeMihomo{current: "bad", groups: map[string][]string{"出口": {"bad", "good"}}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(srv.URL, "secret", 5*time.Second)

	v, err := c.Version(context.Background())
	if err != nil || v != "v1.19.36" {
		t.Fatalf("Version = %q err=%v", v, err)
	}
	groups, err := c.Groups(context.Background())
	if err != nil || len(groups) != 1 || groups[0].Name != "出口" {
		t.Fatalf("Groups = %+v err=%v", groups, err)
	}
	providers, err := c.Providers(context.Background())
	if err != nil || len(providers) != 1 || providers[0].NodeCount != 2 {
		t.Fatalf("Providers = %+v err=%v", providers, err)
	}
	if err := c.Switch(context.Background(), "出口", "good"); err != nil {
		t.Fatalf("Switch 失败: %v", err)
	}
	if f.current != "good" {
		t.Errorf("切换后 current = %q", f.current)
	}
	// 切到不存在的节点应报错（订阅自带的说明项不是真节点）
	if err := c.Switch(context.Background(), "出口", "不存在"); err == nil {
		t.Error("切到不存在的节点应报错")
	}
}

func TestProberReportsReachability(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // 401 也算可达（网络通、只是凭据问题）
	}))
	defer ok.Close()
	p := &Prober{Client: ok.Client(), Target: ok.URL + "/configuration", Timeout: 3 * time.Second}
	res := p.Probe(context.Background())
	if !res.OK || res.Status != http.StatusUnauthorized {
		t.Errorf("探活应判定可达: %+v", res)
	}

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	p2 := &Prober{Client: &http.Client{Timeout: 2 * time.Second}, Target: deadURL + "/x"}
	res2 := p2.Probe(context.Background())
	if res2.OK {
		t.Errorf("探活应判定不可达: %+v", res2)
	}
	if res2.Detail == "" {
		t.Error("不可达应带原因")
	}

	// 代理连不上上游时的 502 网关错误 = 不可达（mihomo 的典型失败响应）
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gw.Close()
	p3 := &Prober{Client: gw.Client(), Target: gw.URL + "/x", Timeout: 2 * time.Second}
	res3 := p3.Probe(context.Background())
	if res3.OK {
		t.Errorf("502 网关错误应判定不可达: %+v", res3)
	}
}

func TestManagerRecoversBySwitchingNode(t *testing.T) {
	f := &fakeMihomo{current: "bad", groups: map[string][]string{"出口": {"bad", "good", "fake-info"}}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	// 目标站的可达性取决于当前节点（读 fake 的当前选中，模拟「换节点后目标站才通」）。
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		c := f.current
		f.mu.Unlock()
		if c != "good" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	ctl := NewClient(srv.URL, "", 5*time.Second)
	prober := &Prober{Client: target.Client(), Target: target.URL + "/configuration", Timeout: 3 * time.Second}
	m := NewManager(ctl, prober, WithGroup("出口"), WithAttempts(3), WithLogger(func(string, ...any) {}))

	res, switched, err := m.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover 失败: %v（res=%+v）", err, res)
	}
	if !switched {
		t.Error("应发生节点切换")
	}
	if !res.OK {
		t.Errorf("自愈后应可达: %+v", res)
	}
}
