package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// TestGatewayRoutes 验证入口网关的路由分流（BR-R4：网关独立于中枢）。
//   - /emby/*   → Emby（去掉 /emby 前缀）
//   - /play/*   → 302 换链端点（不经中枢）
//   - 其它       → 反代给中枢
func TestGatewayRoutes(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hub:" + r.URL.Path))
	}))
	defer hub.Close()
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("emby:" + r.URL.Path))
	}))
	defer emby.Close()

	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = dir + "/media"
	cfg.Emby.BaseURL = emby.URL

	g, err := NewGateway(cfg, st, "test", hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := g.Handler()

	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// 其它路径 → 中枢
	if rec := get("/healthz"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "hub:/healthz") {
		t.Fatalf("fallback: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// /emby/* → Emby，前缀被去掉
	if rec := get("/emby/System/Info/Public"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "emby:/System/Info/Public") {
		t.Fatalf("emby proxy: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// /emby（无尾斜杠）→ Emby /
	if rec := get("/emby"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "emby:/") {
		t.Fatalf("emby root: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// /play/{pickcode} → 换链端点（未收录 pickcode → 404，但路径被网关自己处理、不经中枢）
	rec := get("/play/abcdef")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "hub:") {
		t.Fatalf("play route: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

// TestGatewayFallbackSanitizesForwardedHeaders 验证网关反代到中枢前不会原样透传
// 不可信客户端伪造的 X-Forwarded-Host/Proto/For（BR-5 待办 #5）。
func TestGatewayFallbackSanitizesForwardedHeaders(t *testing.T) {
	type seen struct {
		host, proto, xff, rHost string
	}
	gotCh := make(chan seen, 4)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- seen{
			host:  r.Header.Get("X-Forwarded-Host"),
			proto: r.Header.Get("X-Forwarded-Proto"),
			xff:   r.Header.Get("X-Forwarded-For"),
			rHost: r.Host,
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer hub.Close()

	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = dir + "/media"
	g, err := NewGateway(cfg, st, "test", hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := g.Handler()

	do := func(remoteAddr, host string, headers map[string]string) seen {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		r.RemoteAddr = remoteAddr
		r.Host = host
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
		}
		return <-gotCh
	}

	// 不可信直连：覆盖伪造的 host/proto，并丢弃伪造 XFF（仅保留网关追加的真实对端）。
	untrusted := do("203.0.113.9:1234", "192.168.1.5:8080", map[string]string{
		"X-Forwarded-Host":  "evil.example:9999",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "127.0.0.1",
	})
	if untrusted.host != "192.168.1.5:8080" || untrusted.proto != "http" || untrusted.rHost != "192.168.1.5:8080" {
		t.Fatalf("untrusted sanitized=%+v", untrusted)
	}
	if untrusted.xff != "203.0.113.9" {
		t.Fatalf("untrusted xff=%q want 203.0.113.9", untrusted.xff)
	}

	// 可信代理：保留其给出的 host/proto 与 XFF 链，并由 ReverseProxy 追加网关对端。
	trusted := do("127.0.0.1:5555", "other:1", map[string]string{
		"X-Forwarded-Host":  "10.0.0.2:80",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "203.0.113.9, 10.0.0.3",
	})
	if trusted.host != "10.0.0.2:80" || trusted.proto != "https" {
		t.Fatalf("trusted sanitized=%+v", trusted)
	}
	if trusted.xff != "203.0.113.9, 10.0.0.3, 127.0.0.1" {
		t.Fatalf("trusted xff=%q", trusted.xff)
	}
}

// TestGatewayHubDown 验证中枢不可达时，/emby 路径仍可用（BR-R4 降级承诺）。
func TestGatewayHubDown(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	hubURL := hub.URL
	hub.Close() // 模拟中枢进程挂掉
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("emby:" + r.URL.Path))
	}))
	defer emby.Close()

	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = dir + "/media"
	cfg.Emby.BaseURL = emby.URL
	g, err := NewGateway(cfg, st, "test", hubURL)
	if err != nil {
		t.Fatal(err)
	}
	h := g.Handler()

	// /emby 仍正常
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "emby:/System/Info") {
		t.Fatalf("emby when hub down: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// 其它路径 → 502（中枢不可用），但不影响播放路径
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("fallback when hub down: code=%d", rec.Code)
	}
}
