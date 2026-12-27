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
