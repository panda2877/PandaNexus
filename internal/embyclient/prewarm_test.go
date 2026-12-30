package embyclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestItemPath 确认 strm_rel_path → Emby item Path 的挂载前缀拼接。
func TestItemPath(t *testing.T) {
	cases := []struct {
		mount, rel, want string
	}{
		{"/media", "电影/扬名立万 (2021)/扬名立万 (2021).strm", "/media/电影/扬名立万 (2021)/扬名立万 (2021).strm"},
		{"", "电影/a.strm", "/media/电影/a.strm"},
		{"/media/", "/电影/a.strm", "/media/电影/a.strm"},
		{"/custom", "电视剧/b.strm", "/custom/电视剧/b.strm"},
		{"/media", "", "/media"},
	}
	for _, c := range cases {
		if got := ItemPath(c.mount, c.rel); got != c.want {
			t.Errorf("ItemPath(%q, %q) = %q，期望 %q", c.mount, c.rel, got, c.want)
		}
	}
}

// TestPrewarmPath_FindsItemAfterScanAndProbes 复现真实时序：
// 1) GET /Users 取用户；2) 按 Path 查条目，条目可能第一次还没出现（扫库异步），轮询到出现；
// 3) POST /Items/{id}/PlaybackInfo 触发 Emby 探测（UserId 在 body，不在 URL）。
func TestPrewarmPath_FindsItemAfterScanAndProbes(t *testing.T) {
	const key = "prewarm-test-key"
	const itemPath = "/media/电影/预热测试 (2099)/预热测试 (2099).strm"
	var (
		mu           sync.Mutex
		itemQueries  int
		probeBody    map[string]string
		probeToken   string
		probeMethod  string
		probePath    string
		usersWasHit  bool
		itemPathEcho string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if got := r.Header.Get("X-Emby-Token"); got != key {
			t.Errorf("%s 缺 X-Emby-Token: %q", r.URL.Path, got)
		}
		switch {
		case r.URL.Path == "/Users" && r.Method == http.MethodGet:
			usersWasHit = true
			_, _ = w.Write([]byte(`[{"Id":"u-1","Name":"admin"}]`))
		case r.URL.Path == "/Users/u-1/Items":
			itemQueries++
			itemPathEcho = r.URL.Query().Get("Path")
			if itemQueries < 2 {
				_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
				return
			}
			_, _ = w.Write([]byte(`{"Items":[{"Id":"item-42","Path":"` + itemPath + `"}]}`))
		case r.URL.Path == "/Items/item-42/PlaybackInfo":
			probeMethod = r.Method
			probePath = r.URL.Path
			probeToken = r.Header.Get("X-Emby-Token")
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &probeBody)
			_, _ = w.Write([]byte(`{"MediaSources":[{"RunTimeTicks":1234567890,"MediaStreams":[{"Type":"Video"}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("unexpected " + r.URL.Path))
		}
	}))
	defer srv.Close()
	c := New(srv.URL, key)
	err := c.PrewarmPath(context.Background(), itemPath, PrewarmOptions{
		Wait:     2 * time.Second,
		Interval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("PrewarmPath: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !usersWasHit {
		t.Error("应调用 GET /Users 取首个用户")
	}
	if itemQueries != 2 {
		t.Errorf("应轮询到第 2 次才找到条目，实际查询 %d 次", itemQueries)
	}
	if itemPathEcho != itemPath {
		t.Errorf("条目查询 Path 参数 = %q，期望 %q", itemPathEcho, itemPath)
	}
	if probeMethod != http.MethodPost {
		t.Errorf("PlaybackInfo 应为 POST，实际 %s", probeMethod)
	}
	if probeToken != key {
		t.Errorf("PlaybackInfo 缺 X-Emby-Token: %q", probeToken)
	}
	if probeBody["UserId"] != "u-1" {
		t.Errorf("PlaybackInfo body UserId = %q，期望 u-1", probeBody["UserId"])
	}
	if probePath != "/Items/item-42/PlaybackInfo" {
		t.Errorf("PlaybackInfo 路径 = %q", probePath)
	}
}

// TestPrewarmPath_TimeoutWhenItemNeverAppears：条目一直不在 Emby 库里 → 到时返回清晰错误。
func TestPrewarmPath_TimeoutWhenItemNeverAppears(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_, _ = w.Write([]byte(`[{"Id":"u-1"}]`))
		case "/Users/u-1/Items":
			_, _ = w.Write([]byte(`{"Items":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "key")
	start := time.Now()
	err := c.PrewarmPath(context.Background(), "/media/电影/不存在.strm", PrewarmOptions{
		Wait:     40 * time.Millisecond,
		Interval: 5 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("条目没出现应返回超时错误")
	}
	if !strings.Contains(err.Error(), "预热超时") {
		t.Errorf("错误应说明预热超时，实际 %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("应按 Wait 及时返回，实际耗时 %s", time.Since(start))
	}
}

// TestPrewarmPath_ProbeErrorScrubsKey：PlaybackInfo 非 2xx 时错误带状态码且不泄漏 API Key。
func TestPrewarmPath_ProbeErrorScrubsKey(t *testing.T) {
	const key = "SECRETPREWARMKEY0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_, _ = w.Write([]byte(`[{"Id":"u-1"}]`))
		case "/Users/u-1/Items":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"item-7","Path":"/media/a.strm"}]}`))
		case "/Items/item-7/PlaybackInfo":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom key=" + key))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, key)
	err := c.PrewarmPath(context.Background(), "/media/a.strm", PrewarmOptions{Wait: time.Second, Interval: 5 * time.Millisecond})
	if err == nil {
		t.Fatal("PlaybackInfo 500 应返回错误")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("错误应带 HTTP 500，实际 %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("错误信息泄漏了 API Key: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("响应体里的密钥应被打码: %v", err)
	}
}

func TestPrewarmPath_EmptyBaseURLAndEmptyPath(t *testing.T) {
	c := New("", "key")
	if err := c.PrewarmPath(context.Background(), "/media/a.strm", PrewarmOptions{}); err == nil ||
		!strings.Contains(err.Error(), "emby.base_url") {
		t.Errorf("空 BaseURL 应报未配置 emby.base_url，实际 %v", err)
	}
	c2 := New("http://127.0.0.1:1", "key")
	if err := c2.PrewarmPath(context.Background(), "  ", PrewarmOptions{}); err == nil ||
		!strings.Contains(err.Error(), "缺少条目路径") {
		t.Errorf("空路径应报缺少条目路径，实际 %v", err)
	}
}

// TestPrewarmPath_EmptyUsers：Emby 没有用户时明确报错，不会发出 PlaybackInfo。
func TestPrewarmPath_EmptyUsers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := New(srv.URL, "key")
	err := c.PrewarmPath(context.Background(), "/media/a.strm", PrewarmOptions{Wait: time.Second, Interval: 5 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "没有可用用户") {
		t.Errorf("空 /Users 应报没有可用用户，实际 %v", err)
	}
}

// TestPrewarmPath_EmptyMediaInfoIsError：PlaybackInfo 返回 200 但 MediaSources 为空
// （.strm 直链探测失败，如 115 403）→ 必须报错，不能把没生效当成功。
func TestPrewarmPath_EmptyMediaInfoIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_, _ = w.Write([]byte(`[{"Id":"u-1"}]`))
		case "/Users/u-1/Items":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"item-9","Path":"/media/dead.strm"}]}`))
		case "/Items/item-9/PlaybackInfo":
			_, _ = w.Write([]byte(`{"MediaSources":[{"RunTimeTicks":0,"MediaStreams":[]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	err := c.PrewarmPath(context.Background(), "/media/dead.strm", PrewarmOptions{Wait: time.Second, Interval: 5 * time.Millisecond})
	if err == nil {
		t.Fatal("MediaSources 为空时应报错，实际返回 nil")
	}
	if !strings.Contains(err.Error(), "预热未生效") {
		t.Errorf("错误应提示预热未生效，实际: %v", err)
	}
}
