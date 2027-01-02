package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/store"
)

func TestTCPProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	res := tcpProbe(addr, 2*time.Second)(context.Background())
	if res.Result != health.ResultOK {
		t.Errorf("open port probe=%+v", res)
	}
	if res := tcpProbe("", time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("empty addr probe=%+v", res)
	}
	ln.Close()
	res = tcpProbe(addr, 500*time.Millisecond)(context.Background())
	if res.Result != health.ResultFailed {
		t.Errorf("closed port probe=%+v", res)
	}
}

func TestTMDBProbe(t *testing.T) {
	s, _ := newTestServer(t)
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/configuration" {
			t.Errorf("path=%s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer okSrv.Close()
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer badSrv.Close()

	s.cfg.TMDB.APIKey = ""
	s.cfg.TMDB.BaseURL = okSrv.URL
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("missing key probe=%+v", res)
	}
	s.cfg.TMDB.APIKey = "test-key"
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("ok probe=%+v", res)
	}
	s.cfg.TMDB.BaseURL = badSrv.URL
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("bad probe=%+v", res)
	}
	if res := s.tmdbProbe(nil, context.DeadlineExceeded, time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("client err probe=%+v", res)
	}
}

func TestEmbyAPIProbe(t *testing.T) {
	s, _ := newTestServer(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/System/Info" {
			if r.Header.Get("X-Emby-Token") != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ServerName":"x"}`))
	}))
	defer ts.Close()

	s.cfg.Emby.BaseURL = ""
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no base url probe=%+v", res)
	}
	s.cfg.Emby.BaseURL = ts.URL
	s.cfg.Emby.APIKey = ""
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("public endpoint probe=%+v", res)
	}
	s.cfg.Emby.APIKey = "wrong"
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("bad token probe=%+v", res)
	}
	s.cfg.Emby.APIKey = "tok"
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("token endpoint probe=%+v", res)
	}
}

func TestQuarkProbeInjectable(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Netdisk.QuarkCookie = ""
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no cookie probe=%+v", res)
	}
	s.cfg.Netdisk.QuarkCookie = "c=1"
	orig := quarkProbeFn
	defer func() { quarkProbeFn = orig }()
	quarkProbeFn = func(ctx context.Context, hc *http.Client, cookie string) (bool, string, error) {
		if cookie != "c=1" {
			t.Errorf("cookie=%s", cookie)
		}
		return true, "夸克接口可用", nil
	}
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("ok probe=%+v", res)
	}
	quarkProbeFn = func(ctx context.Context, hc *http.Client, cookie string) (bool, string, error) {
		return false, "HTTP 401", nil
	}
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("failed probe=%+v", res)
	}
}

func TestP115ProbeNoSignalWithoutCookie(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Netdisk.P115Cookie = ""
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no cookie probe=%+v", res)
	}
}

func TestCrossValidateProbe(t *testing.T) {
	s, _ := newTestServer(t)
	probe := s.crossValidateTMDBProbe()
	// 尚无外部探测结果 → no_signal。
	if res := probe(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no snapshot probe=%+v", res)
	}
	s.healthResults["tmdb"] = healthProbeSnapshot{
		res: health.ProbeResult{Target: "tmdb", Result: health.ResultOK, Detail: "HTTP 200"},
		at:  time.Now().UTC(),
	}
	// 无内部状态 → no_signal。
	savedMeta := s.metadata
	s.metadata = nil
	if res := probe(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no metadata probe=%+v", res)
	}
	s.metadata = savedMeta
	// 外部 ok 但内部刮削挂起 → 矛盾，failed。
	s.metadataSuspendedFn = func() bool { return true }
	res := probe(context.Background())
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务异常") {
		t.Errorf("conflict probe=%+v", res)
	}
	// 两边一致 ok。
	s.metadataSuspendedFn = func() bool { return false }
	if res := probe(context.Background()); res.Result != health.ResultOK {
		t.Errorf("consistent probe=%+v", res)
	}
	// 外部失败 + 内部挂起 → 一致（都不可用）。
	s.healthResults["tmdb"] = healthProbeSnapshot{
		res: health.ProbeResult{Target: "tmdb", Result: health.ResultFailed, Detail: "timeout"},
		at:  time.Now().UTC(),
	}
	s.metadataSuspendedFn = func() bool { return true }
	if res := probe(context.Background()); res.Result != health.ResultOK {
		t.Errorf("both down probe=%+v", res)
	}
}

func TestHealthUnitsAPIAndPage(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()
	// 中枢正常；Emby 存活失败两次；夸克无信号。
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "central", Kind: health.KindAlive, Result: health.ResultOK, Detail: "db ok", ElapsedMS: 3})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "emby", Kind: health.KindAlive, Result: health.ResultFailed, Detail: "connection refused", ElapsedMS: 5})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "emby", Kind: health.KindAlive, Result: health.ResultFailed, Detail: "connection refused again", ElapsedMS: 5})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "quark", Kind: health.KindFunction, Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "cross_validate_tmdb", Kind: health.KindDeep, Result: health.ResultFailed, Detail: "外部探测 ok 但内部任务失败（矛盾）"})

	do := login(t, s)
	rec := do(http.MethodGet, "/api/v1/health/units")
	if rec.Code != http.StatusOK {
		t.Fatalf("units api code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Units []HealthUnitJSON `json:"units"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byName := map[string]HealthUnitJSON{}
	for _, u := range resp.Units {
		byName[u.Name] = u
	}
	if len(resp.Units) < 8 {
		t.Fatalf("expected unit list, got %d", len(resp.Units))
	}
	central := byName["central"]
	if central.Alive != health.ResultOK || central.LastProbeAt == "" {
		t.Errorf("central=%+v", central)
	}
	emby := byName["emby"]
	if emby.Alive != health.ResultFailed {
		t.Errorf("emby=%+v", emby)
	}
	if emby.LastError != "connection refused again" {
		t.Errorf("emby last error=%q", emby.LastError)
	}
	if emby.FirstFailure == "" || emby.FirstFailureAt == "" || emby.FailureDuration == "" {
		t.Errorf("emby first failure fields missing: %+v", emby)
	}
	quark := byName["quark"]
	if quark.Function != health.ResultNoSignal || !quark.NoSignal {
		t.Errorf("quark=%+v", quark)
	}
	cross := byName["cross_validate_tmdb"]
	if cross.Deep != health.ResultFailed || !strings.Contains(cross.LastError, "矛盾") {
		t.Errorf("cross=%+v", cross)
	}

	page := do(http.MethodGet, "/health")
	if page.Code != http.StatusOK {
		t.Fatalf("health page code=%d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"应用单元", "中枢自身", "Emby", "无信号", "/api/v1/health/units"} {
		if !strings.Contains(body, want) {
			t.Errorf("health page missing %q", want)
		}
	}

	// 未登录访问被重定向到登录页。
	anon := httptest.NewRecorder()
	s.Handler().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/v1/health/units", nil))
	if anon.Code != http.StatusSeeOther && anon.Code != http.StatusUnauthorized {
		t.Errorf("anon code=%d", anon.Code)
	}
}

func TestEndpointPort(t *testing.T) {
	cases := []struct {
		raw, scheme, addr, port string
	}{
		{"127.0.0.1:8080", "http", "127.0.0.1:8080", "8080"},
		{":8080", "http", ":8080", "8080"},
		{"http://127.0.0.1:8096", "http", "127.0.0.1:8096", "8096"},
		{"socks5://127.0.0.1:7890", "socks5", "127.0.0.1:7890", "7890"},
		{"http://127.0.0.1:9090", "http", "127.0.0.1:9090", "9090"},
		{"https://emby.example.com", "http", "emby.example.com:443", "443"},
		{"", "http", "", ""},
	}
	for _, c := range cases {
		addr, port := endpointPort(c.raw, c.scheme)
		if addr != c.addr || port != c.port {
			t.Errorf("endpointPort(%q)=%q,%q want %q,%q", c.raw, addr, port, c.addr, c.port)
		}
	}
}

func TestHealthLoopSpecsRegistered(t *testing.T) {
	s, _ := newTestServer(t)
	loop := s.HealthLoop()
	if loop == nil {
		t.Fatal("health loop not constructed")
	}
	names := map[string]bool{}
	for _, sp := range loop.Specs() {
		names[sp.Name] = true
	}
	for _, want := range []string{"central", "emby", "proxy", "mihomo", "tmdb", "p115", "quark", "emby_api", "invalid_ratio", "transfer_failed", "organize_backlog", "cross_validate_tmdb"} {
		if !names[want] {
			t.Errorf("missing probe spec %q", want)
		}
	}
	if s.Alerts() == nil {
		t.Error("shared alert manager should be non-nil")
	}
}

// fake115CheckSSO 是离线 115 passport 假服务器（只响应 /app/1.0/web/1.0/check/sso）。
type fake115CheckSSO struct {
	srv  *httptest.Server
	mu   sync.Mutex
	body string
	wait time.Duration

	lastPath   string
	lastCookie string
}

func newFake115CheckSSO(t *testing.T, body string) *fake115CheckSSO {
	t.Helper()
	f := &fake115CheckSSO{body: body}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body, wait := f.body, f.wait
		f.lastPath, f.lastCookie = r.URL.Path, r.Header.Get("Cookie")
		f.mu.Unlock()
		if wait > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(wait):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake115CheckSSO) setBody(body string) {
	f.mu.Lock()
	f.body = body
	f.mu.Unlock()
}

func (f *fake115CheckSSO) p115() *netdisk.P115 {
	return &netdisk.P115{UA: netdisk.DefaultUA, HTTP: f.srv.Client(), PassBase: f.srv.URL}
}

// BR-7 #4：115 探测离线行为矩阵（httptest 假 115，不真连线上接口）。
func TestP115ProbeOfflineBehaviorMatrix(t *testing.T) {
	const (
		validBody   = `{"state":0,"error":"","check_ssd":true,"data":{"user_id":594267360}}`
		invalidBody = `{"state":1,"code":40101032,"message":"请重新登录","error":"请重新登录"}`
	)
	s, _ := newTestServer(t)

	// 1) Cookie 缺失（凭据库无记录且配置为空）→ no_signal。
	s.cfg.Netdisk.P115Cookie = ""
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultNoSignal || !strings.Contains(res.Detail, "未绑定 115 凭据") {
		t.Errorf("missing cookie probe=%+v", res)
	}

	// 2) 有 Cookie 但 115 客户端未初始化 → no_signal。
	s.cfg.Netdisk.P115Cookie = "UID=1_A1_x; CID=c; SEID=s; KID=k"
	saved := s.p115
	s.p115 = nil
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultNoSignal || !strings.Contains(res.Detail, "未初始化") {
		t.Errorf("nil client probe=%+v", res)
	}
	s.p115 = saved

	fake := newFake115CheckSSO(t, validBody)
	s.p115 = fake.p115()

	// 3) Cookie 有效 → ok，且请求打到 check/sso 并带上 Cookie。
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultOK || !strings.Contains(res.Detail, "115 Cookie 有效") {
		t.Errorf("valid cookie probe=%+v", res)
	}
	fake.mu.Lock()
	gotPath, gotCookie := fake.lastPath, fake.lastCookie
	fake.mu.Unlock()
	if gotPath != "/app/1.0/web/1.0/check/sso" || gotCookie != s.cfg.Netdisk.P115Cookie {
		t.Errorf("check/sso 请求 path=%q cookie=%q", gotPath, gotCookie)
	}

	// 4) Cookie 失效（state=1/code=40101032）→ failed（有凭据但验活判定失效）。
	fake.setBody(invalidBody)
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultFailed || !strings.Contains(res.Detail, "115 Cookie 无效：请重新登录") {
		t.Errorf("invalid cookie probe=%+v", res)
	}

	// 5) 非 JSON 响应（网关坏页/风控拦截页，无法判定）→ 按现有 CheckCookie 语义归 failed。
	fake.setBody("<html>502 Bad Gateway</html>")
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultFailed || !strings.Contains(res.Detail, "115 Cookie 无效") {
		t.Errorf("non-json probe=%+v", res)
	}

	// 6) 验活请求失败（服务不可达）→ failed。
	dead := newFake115CheckSSO(t, validBody)
	s.p115 = dead.p115()
	dead.srv.Close()
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultFailed || !strings.Contains(res.Detail, "115 验活失败") {
		t.Errorf("request error probe=%+v", res)
	}

	// 7) 验活超时 → failed（带验活失败细节，不映射成 timeout 枚举）。
	slow := newFake115CheckSSO(t, validBody)
	slow.mu.Lock()
	slow.wait = 300 * time.Millisecond
	slow.mu.Unlock()
	s.p115 = slow.p115()
	if res := s.p115Probe(30 * time.Millisecond)(context.Background()); res.Result != health.ResultFailed || !strings.Contains(res.Detail, "115 验活失败") {
		t.Errorf("timeout probe=%+v", res)
	}
}

// BR-7 #4：p115 探测经 ProbeLoop 的告警闭环：no_signal 不告警，失效 Raise(warning)，恢复 Resolve。
func TestP115ProbeAlertRaiseResolveClosure(t *testing.T) {
	ctx := context.Background()
	s, st := newTestServer(t)
	fake := newFake115CheckSSO(t, `{"state":1,"code":40101032,"message":"请重新登录"}`)
	s.p115 = fake.p115()
	mgr := health.NewManager(st, nil)
	loop := health.NewProbeLoop(mgr, []health.ProbeSpec{
		{Name: "p115", Kind: health.KindFunction, Prober: s.p115Probe(time.Second)},
	}, health.LoopConfig{})

	// 缺凭据 → no_signal，不落告警。
	s.cfg.Netdisk.P115Cookie = ""
	res := loop.RunOnce(ctx)
	if len(res) != 1 || res[0].Result != health.ResultNoSignal {
		t.Fatalf("no cookie results=%+v", res)
	}
	if _, err := st.GetAlertState(ctx, "probe:p115"); err == nil {
		t.Fatalf("no_signal 不应落告警")
	}

	// 凭据失效 → 连续 2 次 failed（V-5e 默认阈值 2）后 warning 告警 open。
	s.cfg.Netdisk.P115Cookie = "UID=bad; CID=c; SEID=s; KID=k"
	res = loop.RunOnce(ctx)
	if res[0].Result != health.ResultFailed {
		t.Fatalf("invalid cookie results=%+v", res)
	}
	if _, err := st.GetAlertState(ctx, "probe:p115"); err == nil {
		t.Fatalf("首次失败不应立即告警（默认阈值 2）")
	}
	res = loop.RunOnce(ctx)
	a, err := st.GetAlertState(ctx, "probe:p115")
	if err != nil || a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("失效应 open/warning: %+v err=%v", a, err)
	}

	// 恢复有效 → ok + Resolve。
	fake.setBody(`{"state":0,"error":"","check_ssd":true,"data":{"user_id":594267360}}`)
	res = loop.RunOnce(ctx)
	if res[0].Result != health.ResultOK {
		t.Fatalf("recovered results=%+v", res)
	}
	a, err = st.GetAlertState(ctx, "probe:p115")
	if err != nil || a.State != "resolved" {
		t.Fatalf("恢复后应 resolved: %+v err=%v", a, err)
	}
}
