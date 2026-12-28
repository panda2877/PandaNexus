package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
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
	cfg.Search.Sources = nil // 测试中来源由用例自行注入，避免默认配置来源写库干扰计数
	cfg.Media.Root = dir + "/media"
	cfg.Netdisk.P115Cookie = "SECRET"
	cfg.TMDB.APIKey = "SECRET"
	cfg.Emby.APIKey = "SECRET"
	return New(cfg, st, "test"), st
}

// login 创建账号并登录，返回带会话 cookie 的请求构造器。
func login(t *testing.T, s *Server) func(method, path string) *httptest.ResponseRecorder {
	t.Helper()
	_ = s.auth.CreateAccount(t.Context(), "tester", "password123")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login code=%d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	return func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.AddCookie(cookie)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr
	}
}

func TestHealthz(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("healthz: %d %q", rec.Code, rec.Body.String())
	}
}

func TestAPIHealth(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "ok" || resp.DB != "ok" || resp.Version != "test" {
		t.Errorf("resp=%+v", resp)
	}
}

func TestAPIConfigRedacted(t *testing.T) {
	s, _ := newTestServer(t)
	do := login(t, s)
	rec := do(http.MethodGet, "/api/v1/config")
	body := rec.Body.String()
	if strings.Contains(body, "SECRET") {
		t.Fatalf("secret leaked: %s", body)
	}
	if !strings.Contains(body, `"***"`) {
		t.Errorf("expected redaction marker: %s", body)
	}
}

func TestHome(t *testing.T) {
	s, _ := newTestServer(t)
	// 未登录跳转登录页
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated /: want 303, got %d", rec.Code)
	}
	do := login(t, s)
	rec = do(http.MethodGet, "/")
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "PandaNexus") || strings.Contains(body, "SECRET") {
		t.Errorf("home body: %s", body)
	}
	// 未知路径 404
	rec = do(http.MethodGet, "/nope")
	if rec.Code != 404 {
		t.Errorf("want 404, got %d", rec.Code)
	}
}
