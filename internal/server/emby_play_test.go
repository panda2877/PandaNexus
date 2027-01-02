package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestEmbyStreamItemID(t *testing.T) {
	cases := []struct {
		path string
		id   string
		ok   bool
	}{
		{"/Videos/7/stream", "7", true},
		{"/videos/7/original.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/videos/7/stream.mkv", "7", true},
		{"/videos/7/originality", "7", true},
		{"/Videos/7/stream.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/Items/12/Download", "12", true},
		{"/Audio/3/stream", "3", true},
		{"/Videos/7/stream", "7", true},
		{"/videos/7/original.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/videos/7/stream.mkv", "7", true},
		{"/videos/7/originality", "7", true},
		{"/Items/7", "", false},
		{"/Videos/7/Images/Backdrop", "", false},
		{"/System/Info", "", false},
		{"/", "", false},
	}
	for _, c := range cases {
		got, ok := embyStreamItemID(c.path)
		if ok != c.ok || got != c.id {
			t.Errorf("embyStreamItemID(%q) = (%q,%v)，期望 (%q,%v)", c.path, got, ok, c.id, c.ok)
		}
	}
}

func TestStrmRelFromEmbyPath(t *testing.T) {
	s := &Server{}
	s.cfg.Emby.MediaMount = "/media"
	cases := []struct {
		path string
		rel  string
		ok   bool
	}{
		{"/media/电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm", "电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm", true},
		{"/media/_drill/a.strm", "_drill/a.strm", true},
		{"/media/电影/扬名立万.mkv", "", false}, // 非 .strm 不拦
		{"/other/a.strm", "", false},      // 前缀不是 media_mount
		{"", "", false},
	}
	for _, c := range cases {
		rel, ok := s.strmRelFromEmbyPath(c.path)
		if ok != c.ok || rel != c.rel {
			t.Errorf("strmRelFromEmbyPath(%q) = (%q,%v)，期望 (%q,%v)", c.path, rel, ok, c.rel, c.ok)
		}
	}
}

func TestStrmRelFromEmbyPathDefaultMount(t *testing.T) {
	// 未配 media_mount 时回退 "/media"。
	s := &Server{}
	rel, ok := s.strmRelFromEmbyPath("/media/x.strm")
	if !ok || rel != "x.strm" {
		t.Fatalf("默认 mount 应解析成功，得到 (%q,%v)", rel, ok)
	}
}

// TestPlayBaseForRequest：Location 前缀按当次请求 Host 派生（BR-5 W-5 / 待办 #5 可信代理白名单）。
func TestPlayBaseForRequest(t *testing.T) {
	const explicitBase = "http://103.39.66.167:60725/play"
	defaultTrusted := []string{"127.0.0.1/32", "::1/128"}
	newReq := func(remoteAddr, host string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		r.RemoteAddr = remoteAddr
		r.Host = host
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		name       string
		base       string
		explicit   bool
		trusted    []string // nil = 用默认白名单
		remoteAddr string
		host       string
		headers    map[string]string
		want       string
	}{
		{"带 X-Forwarded-Host 用该 host（回环可信代理）", explicitBase, true, nil, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}, "http://192.168.1.5:8080/play"},
		{"不带转发头用 r.Host", explicitBase, true, nil, "127.0.0.1:5555", "192.168.1.5:8080", nil, "http://192.168.1.5:8080/play"},
		{"转发 proto 为 https", explicitBase, true, nil, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080", "X-Forwarded-Proto": "https"}, "https://192.168.1.5:8080/play"},
		{"与配置等价用配置原值", explicitBase, true, nil, "127.0.0.1:5555", "other:1",
			map[string]string{"X-Forwarded-Host": "103.39.66.167:60725"}, explicitBase},
		{"未显式配置保持原值", "http://entry.test:60725/play", false, nil, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}, "http://entry.test:60725/play"},
		{"转发 host 逗号列表取第一项", explicitBase, true, nil, "127.0.0.1:5555", "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80, 10.0.0.3:80"}, "http://10.0.0.2:80/play"},
		{"转发 host 带 path 只取 host", explicitBase, true, nil, "127.0.0.1:5555", "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80/foo"}, "http://10.0.0.2:80/play"},
		{"非法转发 host 回退 r.Host", explicitBase, true, nil, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "bad host"}, "http://192.168.1.5:8080/play"},
		{"非法转发 proto 沿用配置 scheme", explicitBase, true, nil, "127.0.0.1:5555", "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80", "X-Forwarded-Proto": "gopher"}, "http://10.0.0.2:80/play"},
		{"不可信直连忽略 X-Forwarded-Host 与 Proto", explicitBase, true, nil, "203.0.113.7:4567", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999", "X-Forwarded-Proto": "https"}, "http://192.168.1.5:8080/play"},
		{"可信网段命中", explicitBase, true, []string{"10.0.0.0/8"}, "10.1.2.3:1234", "other:1",
			map[string]string{"X-Forwarded-Host": "192.168.1.9:8080"}, "http://192.168.1.9:8080/play"},
		{"可信网段未命中回退 r.Host", explicitBase, true, []string{"10.0.0.0/8"}, "192.168.9.9:1234", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999"}, "http://192.168.1.5:8080/play"},
		{"IPv6 回环可信", explicitBase, true, nil, "[::1]:1234", "other:1",
			map[string]string{"X-Forwarded-Host": "192.168.1.6:8080"}, "http://192.168.1.6:8080/play"},
		{"IPv6 CIDR 命中", explicitBase, true, []string{"2001:db8::/32"}, "[2001:db8::5]:1234", "other:1",
			map[string]string{"X-Forwarded-Host": "[2001:db8::1]:8080"}, "http://[2001:db8::1]:8080/play"},
		{"IPv6 未命中回退 r.Host", explicitBase, true, []string{"2001:db8::/32"}, "[2001:db9::5]:1234", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999"}, "http://192.168.1.5:8080/play"},
		{"白名单为空不信任任何代理", explicitBase, true, []string{}, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999"}, "http://192.168.1.5:8080/play"},
		{"白名单非法配置 fail closed", explicitBase, true, []string{"not-a-cidr"}, "127.0.0.1:5555", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999"}, "http://192.168.1.5:8080/play"},
		{"可信代理多跳 XFF 仍采信转发头", explicitBase, true, []string{"127.0.0.1/32", "10.0.0.0/8"}, "127.0.0.1:5555", "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80", "X-Forwarded-For": "203.0.113.9, 10.0.0.3, 10.0.0.4"}, "http://10.0.0.2:80/play"},
		{"不可信直连伪造 XFF 不提升信任", explicitBase, true, nil, "203.0.113.7:4567", "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "evil.example:9999", "X-Forwarded-For": "127.0.0.1"}, "http://192.168.1.5:8080/play"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trusted := tc.trusted
			if trusted == nil {
				trusted = defaultTrusted
			}
			got := playBaseForRequest(tc.base, tc.explicit, newReq(tc.remoteAddr, tc.host, tc.headers), trusted)
			if got != tc.want {
				t.Fatalf("playBaseForRequest=%q want %q", got, tc.want)
			}
		})
	}
}

// TestParseForwardedHost：转发头解析（可信代理才采信、逗号列表取首项、非法值回退 r.Host）。
func TestParseForwardedHost(t *testing.T) {
	trusted := []string{"127.0.0.1/32", "::1/128"}
	r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Host = "192.168.1.5:8080"
	r.Header.Set("X-Forwarded-Host", "10.0.0.2:80, 10.0.0.3:80")
	r.Header.Set("X-Forwarded-Proto", "HTTPS, http")
	host, scheme, ok := parseForwardedHost(r, trusted)
	if !ok || host != "10.0.0.2:80" || scheme != "https" {
		t.Fatalf("got (%q,%q,%v)", host, scheme, ok)
	}
	// 无转发头 → 用 r.Host
	r2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r2.RemoteAddr = "127.0.0.1:5555"
	r2.Host = "192.168.1.5:8080"
	host2, scheme2, ok2 := parseForwardedHost(r2, trusted)
	if !ok2 || host2 != "192.168.1.5:8080" || scheme2 != "" {
		t.Fatalf("got (%q,%q,%v)", host2, scheme2, ok2)
	}
	// 转发 host 非法 → 回退 r.Host
	r3 := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r3.RemoteAddr = "127.0.0.1:5555"
	r3.Host = "192.168.1.5:8080"
	r3.Header.Set("X-Forwarded-Host", "in valid")
	host3, _, ok3 := parseForwardedHost(r3, trusted)
	if !ok3 || host3 != "192.168.1.5:8080" {
		t.Fatalf("got (%q,%v)", host3, ok3)
	}
	// 不可信直连 → 转发头一律忽略（含 proto）
	r4 := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r4.RemoteAddr = "203.0.113.9:5555"
	r4.Host = "192.168.1.5:8080"
	r4.Header.Set("X-Forwarded-Host", "evil.example:80")
	r4.Header.Set("X-Forwarded-Proto", "https")
	host4, scheme4, ok4 := parseForwardedHost(r4, trusted)
	if !ok4 || host4 != "192.168.1.5:8080" || scheme4 != "" {
		t.Fatalf("got (%q,%q,%v)", host4, scheme4, ok4)
	}
}

// TestForwardedClientIP：XFF 多跳按安全口径右→左跳过可信代理；直连不采信 XFF。
func TestForwardedClientIP(t *testing.T) {
	trusted := []string{"127.0.0.1/32", "10.0.0.0/8", "::1/128"}
	mk := func(remoteAddr, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
		r.RemoteAddr = remoteAddr
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		want       string
	}{
		{"直连不采信 XFF", "203.0.113.7:1234", "127.0.0.1", "203.0.113.7"},
		{"可信代理单跳取 XFF", "127.0.0.1:1234", "203.0.113.9", "203.0.113.9"},
		{"多跳跳过可信代理定位客户端", "127.0.0.1:1234", "203.0.113.9, 10.0.0.3, 10.0.0.4", "203.0.113.9"},
		{"无 XFF 返回 RemoteAddr", "10.0.0.2:1234", "", "10.0.0.2"},
		{"IPv6 回环代理", "[::1]:1234", "2001:db8::9", "2001:db8::9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := forwardedClientIP(mk(tc.remoteAddr, tc.xff), trusted); got != tc.want {
				t.Fatalf("forwardedClientIP=%q want %q", got, tc.want)
			}
		})
	}
}

// TestEmbyDirectPlayLocationUsesRequestHost：直链拦截的 302 Location 按当次请求 Host 派生。
// 前提：请求携带有效 Emby 用户 token，且经 mock Emby 上游验证通过。
func TestEmbyDirectPlayLocationUsesRequestHost(t *testing.T) {
	const publicBase = "http://103.39.66.167:60725/play"
	const userToken = "user-token-xyz"

	var rel string
	var itemAPIHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Items" {
			itemAPIHits.Add(1)
		}
		if r.Header.Get("X-Emby-Token") != userToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Items":[{"Id":%q,"Path":%q}]}`, "7", "/media/"+rel)
	}))
	defer upstream.Close()

	do := func(t *testing.T, s *Server, remoteAddr, host, rawTarget string, headers map[string]string) string {
		t.Helper()
		s.embyMu.Lock()
		s.embyPick = nil
		s.embyMu.Unlock()
		r := httptest.NewRequest(http.MethodGet, rawTarget, nil)
		r.RemoteAddr = remoteAddr
		r.Host = host
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		if !s.tryEmbyDirectPlay(rec, r, "/Videos/7/stream") {
			t.Fatal("应命中直链拦截")
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("状态码=%d want %d", rec.Code, http.StatusFound)
		}
		return rec.Header().Get("Location")
	}

	newSrv := func() *Server {
		s, _, _, _, r := newPlayTestServer(t)
		rel = r
		s.cfg.Emby.BaseURL = upstream.URL
		s.cfg.Emby.MediaMount = "/media"
		return s
	}

	// 三种 token 携带方式都要能完成鉴权并命中拦截
	carriers := []struct {
		name   string
		target string
		header map[string]string
	}{
		{"X-Emby-Token 头", "/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": userToken}},
		{"Authorization MediaBrowser Token 头", "/emby/Videos/7/stream?static=true", map[string]string{"Authorization": `MediaBrowser Token="` + userToken + `"`}},
		{"api_key query", "/emby/Videos/7/stream?static=true&api_key=" + userToken, nil},
	}
	for _, c := range carriers {
		t.Run(c.name, func(t *testing.T) {
			s := newSrv()
			s.cfg.Playback.BaseURL = publicBase
			h := map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}
			for k, v := range c.header {
				h[k] = v
			}
			if got := do(t, s, "127.0.0.1:5555", "192.168.1.5:8080", c.target, h); got != "http://192.168.1.5:8080/play/pc-abc123" {
				t.Fatalf("Location=%q", got)
			}
		})
	}

	// 显式配置公网入口 + 不可信直连伪造 X-Forwarded-Host → 忽略转发头，302 用 r.Host
	s4 := newSrv()
	s4.cfg.Playback.BaseURL = publicBase
	if got := do(t, s4, "203.0.113.9:4567", "192.168.1.5:8080", "/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": userToken, "X-Forwarded-Host": "evil.example:9999"}); got != "http://192.168.1.5:8080/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}

	// 显式配置公网入口 + 不带转发头 → 302 到 r.Host
	s2 := newSrv()
	s2.cfg.Playback.BaseURL = publicBase
	if got := do(t, s2, "203.0.113.9:4567", "192.168.1.5:8080", "/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": userToken}); got != "http://192.168.1.5:8080/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}

	// 未显式配置 playback.base_url → Location 仍为原配置值（回归保护）
	s3 := newSrv()
	if got := do(t, s3, "127.0.0.1:5555", "192.168.1.5:8080", "/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": userToken, "X-Forwarded-Host": "192.168.1.5:8080"}); got != "http://entry.test:60725/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}

	// 无 token → 不拦截、不打上游 /Items 接口
	before := itemAPIHits.Load()
	s5 := newSrv()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
	if s5.tryEmbyDirectPlay(rec, r, "/Videos/7/stream") || rec.Code == http.StatusFound {
		t.Fatalf("无 token 不应拦截，code=%d", rec.Code)
	}
	if got := itemAPIHits.Load(); got != before {
		t.Fatalf("无 token 不应请求上游 /Items，调用次数变化 %d → %d", before, got)
	}
}
