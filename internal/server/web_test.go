package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLoginFlow(t *testing.T) {
	s, _ := newTestServer(t)
	// 无账号 → 登录页展示首次设置
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "首次设置") {
		t.Fatalf("setup page: %d", rec.Code)
	}
	// 创建账号
	form := url.Values{"username": {"tester"}, "password": {"password123"}}
	req := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("setup code=%d", rec.Code)
	}
	// 错误口令
	bad := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=wrongpass"))
	bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, bad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login code=%d", rec.Code)
	}
	// 正确登录
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login code=%d body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != sessionCookie {
		t.Fatalf("no session cookie")
	}
	// 带 cookie 访问总览
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "搜盘") {
		t.Fatalf("home authed: %d", rec.Code)
	}
	// 登出后会话失效
	r = httptest.NewRequest(http.MethodPost, "/logout", nil)
	r.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("logout code=%d", rec.Code)
	}
}

func TestAPIRedirectUnauthed(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

func TestPagesRender(t *testing.T) {
	s, _ := newTestServer(t)
	do := login(t, s)
	for _, path := range []string{"/", "/search", "/transfers", "/health", "/onboard", "/reports"} {
		rec := do(http.MethodGet, path)
		if rec.Code != 200 {
			t.Errorf("%s: code=%d", path, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: content-type=%q", path, rec.Header().Get("Content-Type"))
		}
	}
	// 接入页里有二维码与推荐入口
	rec := do(http.MethodGet, "/onboard")
	body := rec.Body.String()
	if !strings.Contains(body, "data:image/png;base64,") || !strings.Contains(body, "/emby") {
		t.Errorf("onboard page missing qr or url")
	}
}

func TestTransferSubmitPage(t *testing.T) {
	s, _ := newTestServer(t)
	ck := s.testLoginCookie(t)
	form := url.Values{"share_url": {"https://115.com/s/abc"}, "target_dir": {"/pandanexus-transfer"}}
	r := httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("submit code=%d body=%s", rec.Code, rec.Body.String())
	}
	tasks, _ := s.st.ListTransferTasks(t.Context(), 10)
	if len(tasks) != 1 || tasks[0].ShareURL != "https://115.com/s/abc" {
		t.Fatalf("tasks=%+v", tasks)
	}
}

func TestEmbyProxyUnconfigured(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

// testLoginCookie 创建账号并返回会话 cookie。
func (s *Server) testLoginCookie(t *testing.T) *http.Cookie {
	t.Helper()
	_ = s.auth.CreateAccount(t.Context(), "tester", "password123")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login failed %d", rec.Code)
	}
	return rec.Result().Cookies()[0]
}
