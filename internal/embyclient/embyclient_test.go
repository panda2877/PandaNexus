package embyclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeEmby 起一个假 Emby：记录收到的请求，并按脚本返回状态码与响应体。
type fakeEmby struct {
	srv    *httptest.Server
	method string
	path   string
	token  string
	hit    int
}

func newFakeEmby(t *testing.T, status int, body string) *fakeEmby {
	t.Helper()
	f := &fakeEmby{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hit++
		f.method = r.Method
		f.path = r.URL.Path
		f.token = r.Header.Get("X-Emby-Token")
		w.WriteHeader(status)
		if body != "" {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	f.srv = srv
	return f
}

func TestRefresh_SendsPostWithToken(t *testing.T) {
	f := newFakeEmby(t, http.StatusNoContent, "")
	c := New(f.srv.URL, "0123456789abcdef0123456789abcdef")
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if f.method != http.MethodPost {
		t.Errorf("方法应为 POST，实际 %s", f.method)
	}
	if f.path != "/Library/Refresh" {
		t.Errorf("路径应为 /Library/Refresh，实际 %s", f.path)
	}
	if f.token != "0123456789abcdef0123456789abcdef" {
		t.Errorf("X-Emby-Token 头未带上: %q", f.token)
	}
	if f.hit != 1 {
		t.Errorf("一次 Refresh 只应发一次请求，实际 %d 次", f.hit)
	}
}

// TestRefresh_BaseURLTrailingSlash 确认基址带尾斜杠时不产生双斜杠路径。
func TestRefresh_BaseURLTrailingSlash(t *testing.T) {
	f := newFakeEmby(t, http.StatusNoContent, "")
	c := New(f.srv.URL+"/", "key")
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if f.path != "/Library/Refresh" {
		t.Errorf("路径应为 /Library/Refresh，实际 %s", f.path)
	}
}

func TestRefresh_Non2xxReturnsError(t *testing.T) {
	f := newFakeEmby(t, http.StatusUnauthorized, "Access token is invalid")
	c := New(f.srv.URL, "key")
	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("非 2xx 应返回错误")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("错误应带状态码，实际 %v", err)
	}
}

func TestRefresh_EmptyBaseURL(t *testing.T) {
	c := New("", "key")
	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("BaseURL 为空应返回错误")
	}
	if !strings.Contains(err.Error(), "emby.base_url") {
		t.Errorf("错误应指明未配置 emby.base_url，实际 %v", err)
	}
}

// TestRefresh_ErrorNotLeakAPIKey 确认错误文本里既没有密钥原文，也没有响应体回显的密钥。
func TestRefresh_ErrorNotLeakAPIKey(t *testing.T) {
	const key = "SECRETEMBYKEY0123456789abcdef"
	f := newFakeEmby(t, http.StatusInternalServerError, "boom key="+key)
	c := New(f.srv.URL, key)
	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("非 2xx 应返回错误")
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("错误信息泄漏了 API Key: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("响应体里的密钥应被打码: %v", err)
	}
}

// TestRefresh_TransportErrorNoKey 确认传输层失败（连不上）时报错且不泄漏密钥。
func TestRefresh_TransportErrorNoKey(t *testing.T) {
	const key = "SECRETEMBYKEY0123456789abcdef"
	c := New("http://127.0.0.1:1", key)
	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("连不上应返回错误")
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("错误信息泄漏了 API Key: %v", err)
	}
}

// TestRefresh_BodyTruncated 确认超长响应体被裁到 200 字节以内。
func TestRefresh_BodyTruncated(t *testing.T) {
	f := newFakeEmby(t, http.StatusInternalServerError, strings.Repeat("x", 1000))
	c := New(f.srv.URL, "key")
	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("非 2xx 应返回错误")
	}
	if n := strings.Count(err.Error(), "x"); n > maxErrBody {
		t.Errorf("响应体应裁到 %d 字节以内，实际 %d", maxErrBody, n)
	}
}
