package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/probe"
)

func TestLibraryLinkRegenAndVerifyJobs(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	fake := linkprovider.NewFake(linkprovider.FakeScript{URL: "https://cdn.fake/p?sign=SECRET", ExpireAt: time.Now().Add(time.Hour)})
	svc, err := library.NewService(st, fake, library.Config{
		Root: s.cfg.Media.Root, PlayBaseURL: s.cfg.PlayBaseURL(), DisableWriteback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.library = svc
	s.linkVerifyProbeFn = func(ctx context.Context, rawURL string, opts probe.Options) probe.LinkResult {
		return probe.LinkResult{Status: 200, ContentType: "video/mp4"}
	}

	// 登录拿 Cookie，构造支持 GET/POST 的客户端
	_ = s.auth.CreateAccount(t.Context(), "tester", "password123")
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(loginRec, loginReq)
	cookie := loginRec.Result().Cookies()[0]
	do := func(method, target, body, ctype string) *httptest.ResponseRecorder {
		var rdr *strings.Reader = strings.NewReader(body)
		req := httptest.NewRequest(method, target, rdr)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		req.AddCookie(cookie)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		return rr
	}
	body := do(http.MethodGet, "/library", "", "").Body.String()
	for _, want := range []string{`action="/library/links/verify"`, `action="/library/links/regen"`, `data-confirm=`} {
		if !strings.Contains(body, want) {
			t.Errorf("/library missing %q", want)
		}
	}

	// 1) 非法前缀拒绝且不入任务
	recBad := do(http.MethodPost, "/library/links/regen", "play_base=ftp%3A%2F%2Fbad&scope=all", "application/x-www-form-urlencoded")
	if recBad.Code != http.StatusSeeOther || !strings.Contains(recBad.Header().Get("Location"), "err=") {
		t.Fatalf("bad play_base redirect=%d loc=%q", recBad.Code, recBad.Header().Get("Location"))
	}

	// 2) 全量重生成 302：把 direct 的流浪地球也转成 302 换链
	rec := do(http.MethodPost, "/library/links/regen", "scope=all", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("regen code=%d", rec.Code)
	}
	snap := waitJobDone(t, s, rec.Header().Get("Location"))
	if snap.Status != "done" || snap.Failed != 0 || snap.OK != 2 {
		t.Fatalf("regen job snapshot=%+v", snap)
	}
	if snap.Written == 0 {
		t.Errorf("expected some .strm rewritten: %+v", snap)
	}
	// 检查库内 direct 数归零、流浪地球 .strm 含 /play/ 且不含 sign=
	l2, _ := st.GetStrmLink(t.Context(), 2)
	// seedLibrary 第一条 ID 不假定固定，遍历验证
	links, _ := st.ListStrmLinks(t.Context())
	for _, l := range links {
		if l.Mode != library.ModeDirect {
			continue
		}
		t.Errorf("link still in direct mode after regen: %+v", l)
	}
	_ = l2
	for _, row := range links {
		m, _ := st.GetMediaItem(t.Context(), row.MediaItemID)
		content, rerr := readStrmText(s.cfg.Media.Root, m.StrmRelPath)
		if rerr != nil || !strings.Contains(content, "/play/") || strings.Contains(content, "sign=") {
			t.Errorf("strm content invalid after regen (%s): %q err=%v", m.StrmRelPath, content, rerr)
		}
	}

	// 3) 对单条发起校验 → 完成且 API 快照不含直链原文 sign=SECRET
	rec2 := do(http.MethodPost, "/library/links/verify", "item_id=1", "application/x-www-form-urlencoded")
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("verify code=%d", rec2.Code)
	}
	snap2 := waitJobDone(t, s, rec2.Header().Get("Location"))
	if snap2.OK != 1 || snap2.Failed != 0 {
		t.Fatalf("verify snapshot=%+v", snap2)
	}
	api := do(http.MethodGet, "/api/v1/library/jobs/"+snap2.ID, "", "")
	if api.Code != http.StatusOK || strings.Contains(api.Body.String(), "SECRET") {
		t.Fatalf("job api code=%d leaked secret? %s", api.Code, api.Body.String()[:200])
	}
}

func readStrmText(root, rel string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, rel))
	return string(b), err
}

func waitJobDone(t *testing.T, s *Server, loc string) LinkJobSnapshot {
	t.Helper()
	jid := ""
	for _, part := range strings.Split(strings.TrimPrefix(loc, "/library?"), "&") {
		if strings.HasPrefix(part, "job=") {
			jid = strings.TrimPrefix(part, "job=")
		}
	}
	if jid == "" {
		t.Fatalf("job id not in redirect %q", loc)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := s.getLibraryLinkJob(jid); ok && snap.Status == "done" {
			return snap
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish within deadline", jid)
	return LinkJobSnapshot{}
}

func TestPlaybackDisableWritebackDefaultTrue(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte("server:\n  addr: 127.0.0.1:8081\nplayback:\n  base_url: http://example.invalid/play\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Playback.DisableWriteback {
		t.Fatal("DisableWriteback default should be true after user opted to close UA learning writeback")
	}
}
