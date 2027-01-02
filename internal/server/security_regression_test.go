package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pandanexus/internal/auth"
	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// TestGatewayEmbyDirectPlaySecurityMatrix 是入口层安全回归测试：
// 网关 /emby 直链拦截在鉴权前短路返回 302，任何匿名、伪造 token、伪造中枢会话、枚举 ID 的请求
// 都绝不能拿到指向 /play/ 或外部 CDN 的 302，必须由上游 Emby 决定响应。
func TestGatewayEmbyDirectPlaySecurityMatrix(t *testing.T) {
	var itemsCalls int64
	const realUserToken = "user-token-valid-0123456789abcdef"
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Items" {
			atomic.AddInt64(&itemsCalls, 1)
			tok := r.Header.Get("X-Emby-Token")
			if tok != realUserToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"7","Path":"/media/电影/华语电影/测试片/测试片.strm"}]}`))
			return
		}
		// 非拦截请求透传到 Emby 上游：只有合法用户 token 才返回 200，其余一律 401。
		tok := r.Header.Get("X-Emby-Token")
		if tok == "" {
			q := r.URL.Query().Get("api_key")
			if q != "" {
				tok = q
			}
		}
		if tok != realUserToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("emby upstream unauthorized"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("upstream ok"))
	}))
	defer emby.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = filepath.Join(dir, "media")
	cfg.Server.BaseURL = "http://entry.test:60725"
	cfg.Playback.BaseURL = "http://entry.test:60725/play"
	cfg.Emby.BaseURL = emby.URL
	cfg.Emby.APIKey = "server-admin-api-key-should-not-be-used-for-user"
	cfg.Emby.MediaMount = "/media"

	if _, err := st.InsertMediaItem(context.Background(), store.MediaItem{
		Kind: "movie", Title: "测试片", Year: 2024,
		P115FileID: "f-sec-1", P115Pickcode: "pc-sec-1",
		StrmRelPath: "电影/华语电影/测试片/测试片.strm", State: "已入库",
	}); err != nil {
		t.Fatal(err)
	}

	gw, err := NewGateway(cfg, st, "test", "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	gwHandler := gw.Handler()

	// 已存在账号时 POST /setup 不得覆盖账号。
	ctx := context.Background()
	asvc := auth.NewService(st, auth.Config{})
	if err := asvc.CreateAccount(ctx, "owner", "owner-pass-123"); err != nil {
		t.Fatal(err)
	}
	setupReq := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=attacker&password=attacker-pass-999"))
	setupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setupRec := httptest.NewRecorder()
	gw.srv.Handler().ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /setup 已有账号应 303，得到 %d", setupRec.Code)
	}
	if _, err := asvc.Authenticate(ctx, "owner", "owner-pass-123", "127.0.0.1", "test"); err != nil {
		t.Fatalf("原有账号口令不应被 /setup 覆盖: %v", err)
	}
	if _, err := asvc.Authenticate(ctx, "attacker", "attacker-pass-999", "127.0.0.1", "test"); err == nil {
		t.Fatal("不应通过 /setup 创建攻击者账号")
	}

	paths := []string{
		"/emby/Videos/7/stream?static=true",
		"/emby/Videos/7/stream",
		"/emby/Videos/7/stream.mkv",
		"/emby/Videos/7/original",
		"/emby/Videos/7/original.mkv",
		"/emby/videos/7/Stream?static=true",
		"/emby/Audio/7/stream",
		"/emby/Items/7/Download",
		"/emby/Videos/1/stream?static=true",
		"/emby/Videos/2/stream?static=true",
		"/emby/Videos/3/stream?static=true",
		"/emby/Videos/100/stream?static=true",
	}

	do := func(path string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		gwHandler.ServeHTTP(rec, r)
		return rec
	}

	for _, p := range paths {
		cases := []struct {
			name string
			hdr  map[string]string
		}{
			{"无 token", nil},
			{"伪造 X-Emby-Token", map[string]string{"X-Emby-Token": "forged-emby-token"}},
			{"伪造 Authorization", map[string]string{"Authorization": `MediaBrowser Token="forged-auth-token"`}},
			{"伪造中枢 session 但无 Emby token", map[string]string{"Cookie": "pn_session=forged-central-cookie"}},
			{"伪造 api_key query", map[string]string{}},
		}
		for _, tc := range cases {
			path := p
			if tc.name == "伪造 api_key query" {
				sep := "?"
				if strings.Contains(path, "?") {
					sep = "&"
				}
				path += sep + "api_key=forged-query-token"
			}
			before := atomic.LoadInt64(&itemsCalls)
			rec := do(path, tc.hdr)
			loc := rec.Header().Get("Location")
			if rec.Code == http.StatusFound || strings.Contains(loc, "/play/") || strings.Contains(loc, "115cdn") {
				t.Fatalf("%s %s 未授权竟返回 %d Location=%q", tc.name, path, rec.Code, loc)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s 应透传上游返回 401，得到 %d", tc.name, path, rec.Code)
			}
			if tc.name == "无 token" && atomic.LoadInt64(&itemsCalls) != before {
				t.Fatalf("无 token 时不应调用上游 /Items（path=%s）", path)
			}
		}
	}

	// 正对照：持合法用户 token 才能拿到 302 → /play/<pickcode>。
	rec := do("/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": realUserToken})
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/play/pc-sec-1") {
		t.Fatalf("合法用户 token 应 302 到 /play/pc-sec-1，得到 %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	// 转码参数不拦截。
	before := atomic.LoadInt64(&itemsCalls)
	rec = do("/emby/Videos/7/stream?VideoCodec=h264&TranscodingContainer=ts", map[string]string{"X-Emby-Token": realUserToken})
	if rec.Code != http.StatusOK || atomic.LoadInt64(&itemsCalls) != before {
		t.Fatalf("转码参数应透传 Emby 且不查直链，code=%d", rec.Code)
	}
}

// TestLoginLockHTTPWallClockDoesNotExtendUnderHammer 通过真实 HTTP /login 与真实墙钟验证：
// 锁定期内高频错误尝试不续期，原始锁定期满后正确口令仍能立即登录成功并拿到可用会话。
func TestLoginLockHTTPWallClockDoesNotExtendUnderHammer(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "lock.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = filepath.Join(dir, "media")
	s := New(cfg, st, "test")
	const window = 2500 * time.Millisecond
	s.auth = auth.NewService(st, auth.Config{LockWindow: window, MaxFails: 5, LockMax: 20 * time.Second})
	if err := s.auth.CreateAccount(context.Background(), "tester", "correct-pass-123"); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	login := func(pw string) (int, string, string) {
		resp, err := client.PostForm(srv.URL+"/login", url.Values{"username": {"tester"}, "password": {pw}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var sb strings.Builder
		_, _ = io.Copy(&sb, resp.Body)
		tok := ""
		for _, c := range resp.Cookies() {
			if c.Name == sessionCookie {
				tok = c.Value
			}
		}
		return resp.StatusCode, sb.String(), tok
	}

	for i := 1; i <= 5; i++ {
		code, body, _ := login("wrong-pass")
		if code != http.StatusUnauthorized || !strings.Contains(body, "用户名或密码错误") {
			t.Fatalf("第 %d 次真实错密应提示口令错误，得到 %d %q", i, code, body)
		}
	}
	lastFailAt, ok, err := st.LatestLoginFailureAt(context.Background(), "tester", "127.0.0.1")
	if err != nil || !ok {
		t.Fatalf("取最近真实失败时间失败 ok=%v err=%v", ok, err)
	}
	code, body, _ := login("wrong-pass")
	if code != http.StatusUnauthorized || !strings.Contains(body, "登录失败次数过多") {
		t.Fatalf("第 6 次应进入锁定提示，得到 %d %q", code, body)
	}

	// 锁定期间密集锤 12 次（总耗时远小于 2.5s 窗口），全部应保持锁定拒绝。
	for i := 0; i < 12; i++ {
		code, body, _ = login("wrong-pass")
		if code != http.StatusUnauthorized || !strings.Contains(body, "登录失败次数过多") {
			t.Fatalf("锁定期拒绝应保持锁定文案，得到 %d %q", code, body)
		}
		time.Sleep(30 * time.Millisecond)
	}

	// 对齐第 5 次真实失败的精确时间 + 锁定时长 + 100ms 余量：
	// 若锁定拒绝刷新锁定起点，此刻距最后一次 hammer 只有约 0.3s，仍必在锁定中；
	// 不刷新起点则原始锁定期已满，正确密码应立即放行。
	target := lastFailAt.Add(window).Add(100 * time.Millisecond)
	if d := time.Until(target); d > 0 {
		time.Sleep(d)
	}
	code, _, tok := login("correct-pass-123")
	if code != http.StatusSeeOther || tok == "" {
		t.Fatalf("原始锁定期满后正确密码应 303 并发会话（即使刚持续锤过），得到 code=%d tok_len=%d", code, len(tok))
	}

	// 校验拿到的会话真实可用。
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/sources", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	r2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("登录会话访问 API 应 200，得到 %d", r2.StatusCode)
	}

	logs, err := st.ListLoginLogs(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	realFails, lockedRejects := 0, 0
	for _, l := range logs {
		if l.Locked {
			lockedRejects++
		} else if !l.OK {
			realFails++
		}
	}
	if realFails != 5 || lockedRejects != 13 {
		t.Fatalf("login_log 口径错误：realFails=%d（期望 5）lockedRejects=%d（期望 13）", realFails, lockedRejects)
	}
}
