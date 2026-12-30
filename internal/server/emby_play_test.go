package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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

// TestPlayBaseForRequest：Location 前缀按当次请求 Host 派生（BR-5 W-5）。
func TestPlayBaseForRequest(t *testing.T) {
	const explicitBase = "http://103.39.66.167:60725/play"
	newReq := func(host string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		r.Host = host
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		name     string
		base     string
		explicit bool
		host     string
		headers  map[string]string
		want     string
	}{
		{"带 X-Forwarded-Host 用该 host", explicitBase, true, "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}, "http://192.168.1.5:8080/play"},
		{"不带转发头用 r.Host", explicitBase, true, "192.168.1.5:8080", nil, "http://192.168.1.5:8080/play"},
		{"转发 proto 为 https", explicitBase, true, "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080", "X-Forwarded-Proto": "https"}, "https://192.168.1.5:8080/play"},
		{"与配置等价用配置原值", explicitBase, true, "other:1",
			map[string]string{"X-Forwarded-Host": "103.39.66.167:60725"}, explicitBase},
		{"未显式配置保持原值", "http://entry.test:60725/play", false, "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}, "http://entry.test:60725/play"},
		{"转发 host 逗号列表取第一项", explicitBase, true, "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80, 10.0.0.3:80"}, "http://10.0.0.2:80/play"},
		{"转发 host 带 path 只取 host", explicitBase, true, "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80/foo"}, "http://10.0.0.2:80/play"},
		{"非法转发 host 回退 r.Host", explicitBase, true, "192.168.1.5:8080",
			map[string]string{"X-Forwarded-Host": "bad host"}, "http://192.168.1.5:8080/play"},
		{"非法转发 proto 沿用配置 scheme", explicitBase, true, "other:1",
			map[string]string{"X-Forwarded-Host": "10.0.0.2:80", "X-Forwarded-Proto": "gopher"}, "http://10.0.0.2:80/play"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := playBaseForRequest(tc.base, tc.explicit, newReq(tc.host, tc.headers))
			if got != tc.want {
				t.Fatalf("playBaseForRequest=%q want %q", got, tc.want)
			}
		})
	}
}

// TestParseForwardedHost：转发头解析（逗号列表取首项、非法值回退 r.Host）。
func TestParseForwardedHost(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r.Host = "192.168.1.5:8080"
	r.Header.Set("X-Forwarded-Host", "10.0.0.2:80, 10.0.0.3:80")
	r.Header.Set("X-Forwarded-Proto", "HTTPS")
	host, scheme, ok := parseForwardedHost(r)
	if !ok || host != "10.0.0.2:80" || scheme != "https" {
		t.Fatalf("got (%q,%q,%v)", host, scheme, ok)
	}
	// 无转发头 → 用 r.Host
	r2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r2.Host = "192.168.1.5:8080"
	host2, scheme2, ok2 := parseForwardedHost(r2)
	if !ok2 || host2 != "192.168.1.5:8080" || scheme2 != "" {
		t.Fatalf("got (%q,%q,%v)", host2, scheme2, ok2)
	}
	// 转发 host 非法 → 回退 r.Host
	r3 := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	r3.Host = "192.168.1.5:8080"
	r3.Header.Set("X-Forwarded-Host", "in valid")
	host3, _, ok3 := parseForwardedHost(r3)
	if !ok3 || host3 != "192.168.1.5:8080" {
		t.Fatalf("got (%q,%v)", host3, ok3)
	}
}

// TestEmbyDirectPlayLocationUsesRequestHost：直链拦截的 302 Location 按当次请求 Host 派生。
func TestEmbyDirectPlayLocationUsesRequestHost(t *testing.T) {
	const publicBase = "http://103.39.66.167:60725/play"
	seed := func(s *Server) {
		s.embyPick = map[string]embyPickEntry{"7": {pickcode: "pc-abc123", expireAt: time.Now().Add(time.Minute)}}
	}
	do := func(t *testing.T, s *Server, host string, headers map[string]string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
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

	// 显式配置公网入口 + 局域网客户端（带转发头）→ 302 到内网地址
	s, _, _, _, _ := newPlayTestServer(t)
	s.cfg.Playback.BaseURL = publicBase
	seed(s)
	if got := do(t, s, "192.168.1.5:8080", map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}); got != "http://192.168.1.5:8080/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}

	// 显式配置公网入口 + 不带转发头 → 302 到 r.Host
	s2, _, _, _, _ := newPlayTestServer(t)
	s2.cfg.Playback.BaseURL = publicBase
	seed(s2)
	if got := do(t, s2, "192.168.1.5:8080", nil); got != "http://192.168.1.5:8080/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}

	// 未显式配置 playback.base_url → Location 仍为原配置值（回归保护）
	s3, _, _, _, _ := newPlayTestServer(t)
	seed(s3)
	if got := do(t, s3, "192.168.1.5:8080", map[string]string{"X-Forwarded-Host": "192.168.1.5:8080"}); got != "http://entry.test:60725/play/pc-abc123" {
		t.Fatalf("Location=%q", got)
	}
}
