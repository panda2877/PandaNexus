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
