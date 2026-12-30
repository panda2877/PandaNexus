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
	"pandanexus/internal/store"
)

// playFake 是按 UA 取链的假适配器。
type playFake struct{ calls []string }

func (f *playFake) Fetch(_ context.Context, _ string) (string, time.Time, error) {
	return f.FetchWithUA(context.Background(), "", "default-ua")
}

func (f *playFake) FetchWithUA(_ context.Context, _ string, ua string) (string, time.Time, error) {
	f.calls = append(f.calls, ua)
	return "https://cdn.example.invalid/oss/movie.mkv?ua=" + ua, time.Now().Add(48 * time.Hour), nil
}

func newPlayTestServer(t *testing.T) (*Server, *store.Store, *playFake, int64, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir + "/p.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = filepath.Join(dir, "media")
	cfg.Server.BaseURL = "http://entry.test:60725"
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	s := New(cfg, st, "test")
	fake := &playFake{}
	svc, err := library.NewService(st, fake, library.Config{
		Root: cfg.Media.Root, PlayBaseURL: cfg.PlayBaseURL(),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.library = svc
	rel := "电影/科幻/星际穿越 (2014)/星际穿越 (2014) - 1080p.strm"
	id, err := st.InsertMediaItem(t.Context(), store.MediaItem{
		Kind: "movie", Title: "星际穿越", Year: 2014,
		P115FileID: "2487351124349156945", P115Pickcode: "pc-abc123",
		P115Path: "/电影/星际穿越.mkv", StrmRelPath: rel, Category: "科幻", State: library.StateScraped,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, st, fake, id, rel
}

// TestPlayEndpointRedirectsWithRequestUA：/play/{pickcode} 公开、按请求 UA 取链、302 到 CDN。
func TestPlayEndpointRedirectsWithRequestUA(t *testing.T) {
	s, _, fake, _, _ := newPlayTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/play/pc-abc123", nil)
	req.Header.Set("User-Agent", "Infuse/7.6")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("状态码 = %d，期望 302：%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "ua=Infuse/7.6") {
		t.Fatalf("Location = %q，应按请求 UA 签发", loc)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "Infuse/7.6" {
		t.Fatalf("取链 UA = %v，期望 [Infuse/7.6]", fake.calls)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q，期望 no-store", cc)
	}
}

// TestPlayEndpointUnknownPickcode：未收录的 pickcode → 404。
func TestPlayEndpointUnknownPickcode(t *testing.T) {
	s, _, _, _, _ := newPlayTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/play/nope", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404", rec.Code)
	}
}

// TestPlayEndpointAfterResetDirect：direct 条目重置回 redirect 后，/play/{pickcode} 302 仍正常。
func TestPlayEndpointAfterResetDirect(t *testing.T) {
	s, st, fake, id, rel := newPlayTestServer(t)
	play := func(ua string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/play/pc-abc123", nil)
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	// 前置：同一 UA 两次命中 → 回写直链（mode=direct）。
	if rec := play("Infuse/7.6"); rec.Code != http.StatusFound {
		t.Fatalf("第 1 次 code=%d", rec.Code)
	}
	if rec := play("Infuse/7.6"); rec.Code != http.StatusFound {
		t.Fatalf("第 2 次 code=%d", rec.Code)
	}
	l, err := st.GetStrmLink(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != library.ModeDirect {
		t.Fatalf("前置条件：mode=%q，期望 direct", l.Mode)
	}
	// 重置回 redirect。
	res, err := s.library.ResetDirectToRedirect(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reset != 1 {
		t.Fatalf("重置统计 = %+v", res)
	}
	b, err := os.ReadFile(filepath.Join(s.cfg.Media.Root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != s.cfg.PlayBaseURL()+"/pc-abc123" {
		t.Fatalf("重置后 .strm = %q，期望换链地址", got)
	}
	// /play/{pickcode} 仍 302（按当次请求 UA 取链，no-store）。
	callsBefore := len(fake.calls)
	rec := play("Chrome/131")
	if rec.Code != http.StatusFound {
		t.Fatalf("重置后 /play code=%d，期望 302：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "ua=Chrome/131") {
		t.Fatalf("Location = %q，应按请求 UA 签发", loc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q，期望 no-store", cc)
	}
	if len(fake.calls) != callsBefore+1 {
		t.Fatalf("取链调用次数 %d → %d，期望 +1", callsBefore, len(fake.calls))
	}
}

// TestPlayEndpointWritebackAfterSecondPlay：同一 UA 两次命中 → .strm 回写直链（方案 2）。
func TestPlayEndpointWritebackAfterSecondPlay(t *testing.T) {
	s, _, _, id, rel := newPlayTestServer(t)
	play := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/play/pc-abc123", nil)
		req.Header.Set("User-Agent", "Infuse/7.6")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := play(); rec.Code != http.StatusFound {
		t.Fatalf("第 1 次 code=%d", rec.Code)
	}
	if rec := play(); rec.Code != http.StatusFound {
		t.Fatalf("第 2 次 code=%d", rec.Code)
	}
	b, err := os.ReadFile(filepath.Join(s.cfg.Media.Root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); !strings.Contains(got, "ua=Infuse/7.6") {
		t.Fatalf(".strm = %q，第 2 次后应回写为该 UA 的直链", got)
	}
	l, err := s.st.GetStrmLink(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != library.ModeDirect || l.PlayerUA != "Infuse/7.6" {
		t.Fatalf("link = %+v", l)
	}
}
