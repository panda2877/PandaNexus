package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// uaFake 是按 UA 取链的假适配器（BR-5 方案 1+2 的测试替身）。
type uaFake struct {
	url    func(ua string) string
	expire time.Time
	calls  []string
}

func (f *uaFake) Fetch(ctx context.Context, fileID string) (string, time.Time, error) {
	return f.FetchWithUA(ctx, fileID, "default-ua")
}

func (f *uaFake) FetchWithUA(ctx context.Context, fileID, ua string) (string, time.Time, error) {
	f.calls = append(f.calls, ua)
	return f.url(ua), f.expire, nil
}

type playEnv struct {
	st     *store.Store
	svc    *Service
	fake   *uaFake
	now    time.Time
	root   string
	item   int64
	rel    string
	pc     string
	baseUL string
}

func newPlayEnv(t *testing.T) *playEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "play.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rel, err := strm.MovieRelPath("科幻", testTitle, 2014, 0, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	env := &playEnv{
		st: st, root: t.TempDir(), rel: rel, pc: "c61lekjsvw6k7dmci",
		baseUL: "http://entry.test:60725/play",
		now:    time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
	}
	env.fake = &uaFake{
		expire: env.now.Add(76 * time.Hour),
		url: func(ua string) string {
			return "https://cdn.example.invalid/oss/x.mkv?t=" + env.now.Add(76*time.Hour).Format("v") + "&ua=" + ua
		},
	}
	svc, err := NewService(st, env.fake, Config{
		Root: env.root, RenewPolicy: RenewExpire, RenewSkew: 10 * time.Minute,
		Now:         func() time.Time { return env.now },
		PlayBaseURL: env.baseUL,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.svc = svc
	id, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: testTitle, Year: 2014,
		P115FileID: "2487351124349156945", P115Pickcode: env.pc,
		P115Path: "/电影/科幻/x.mkv", StrmRelPath: rel, Category: "科幻", State: StateScraped,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.item = id
	return env
}

func (e *playEnv) strmContent(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.root, e.rel))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// TestIndexWritesPlayEndpoint：方案 1 —— 入库写的 .strm 是 302 换链地址，不是直链。
func TestIndexWritesPlayEndpoint(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	res, err := env.svc.Index(ctx, env.item, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := env.baseUL + "/" + env.pc
	if got := env.strmContent(t); got != want {
		t.Fatalf(".strm 内容 = %q, 期望 %q", got, want)
	}
	if len(env.fake.calls) != 0 {
		t.Fatalf("入库不应调 115 取链（否则 UA 无从得知），实际调用 %d 次", len(env.fake.calls))
	}
	l, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != ModeRedirect || l.Pickcode != env.pc {
		t.Fatalf("link mode=%q pickcode=%q, 期望 redirect/%s", l.Mode, l.Pickcode, env.pc)
	}
	if res.ExpireAt != (time.Time{}) && !res.ExpireAt.IsZero() {
		t.Fatalf("redirect 模式不应有过期时间，得到 %v", res.ExpireAt)
	}
}

// TestResolveRedirectLearnAndWriteback：UA 学习 —— 同一 UA 第 2 次命中回写直链，第 3 次不再调 115。
func TestResolveRedirectLearnAndWriteback(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	const ua = "Infuse/7.6"
	const wantURL = "https://cdn.example.invalid/oss/x.mkv?t=v&ua=Infuse/7.6"

	// 第 1 次：按当次 UA 取链，.strm 仍为换链地址。
	tr, err := env.svc.ResolveRedirect(ctx, env.pc, ua)
	if err != nil {
		t.Fatal(err)
	}
	if tr.URL != wantURL || tr.Writeback || tr.Mode != ModeRedirect {
		t.Fatalf("第 1 次: url=%q writeback=%v mode=%q", tr.URL, tr.Writeback, tr.Mode)
	}
	if got := env.strmContent(t); got != env.baseUL+"/"+env.pc {
		t.Fatalf("第 1 次后 .strm = %q，仍应是换链地址", got)
	}

	// 第 2 次：同一 UA → 回写直链。
	tr, err = env.svc.ResolveRedirect(ctx, env.pc, ua)
	if err != nil {
		t.Fatal(err)
	}
	if !tr.Writeback || tr.Mode != ModeDirect {
		t.Fatalf("第 2 次应回写直链，得到 writeback=%v mode=%q", tr.Writeback, tr.Mode)
	}
	if got := env.strmContent(t); got != wantURL {
		t.Fatalf("第 2 次后 .strm = %q，期望直链 %q", got, wantURL)
	}
	l, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != ModeDirect || l.PlayerUA != ua || l.PlayerUAHits != 2 || l.MultiUA {
		t.Fatalf("link = %+v", l)
	}

	// 第 3 次：命中已回写直链，不再调 115。
	calls := len(env.fake.calls)
	tr, err = env.svc.ResolveRedirect(ctx, env.pc, ua)
	if err != nil {
		t.Fatal(err)
	}
	if tr.URL != wantURL || len(env.fake.calls) != calls {
		t.Fatalf("第 3 次应命中缓存直链且不调 115：url=%q calls %d→%d", tr.URL, calls, len(env.fake.calls))
	}
}

// TestResolveRedirectMultiUADisablesWriteback：见到第二个 UA → 永不再回写，.strm 复位为换链地址。
func TestResolveRedirectMultiUADisablesWriteback(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	// UA-A 两次 → 已回写直链。
	for i := 0; i < 2; i++ {
		if _, err := env.svc.ResolveRedirect(ctx, env.pc, "Infuse/7.6"); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.Mode != ModeDirect {
		t.Fatalf("前置条件：应已回写直链，mode=%q", l.Mode)
	}
	// UA-B 来了（.strm 曾回落为换链地址时才可能走到这里，这里直接调端点模拟）。
	tr, err := env.svc.ResolveRedirect(ctx, env.pc, "Chrome/131")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Writeback || tr.Mode != ModeRedirect {
		t.Fatalf("见到第二个 UA 后不得回写：writeback=%v mode=%q", tr.Writeback, tr.Mode)
	}
	if got := env.strmContent(t); got != env.baseUL+"/"+env.pc {
		t.Fatalf("多 UA 后 .strm 应复位为换链地址，得到 %q", got)
	}
	l, _ = env.st.GetStrmLink(ctx, env.item)
	if !l.MultiUA {
		t.Fatal("应置 multi_ua")
	}
	// 之后即使 UA-A 连播多次也不回写。
	for i := 0; i < 3; i++ {
		tr, err = env.svc.ResolveRedirect(ctx, env.pc, "Infuse/7.6")
		if err != nil {
			t.Fatal(err)
		}
		if tr.Writeback {
			t.Fatalf("multi_ua 后第 %d 次仍回写了直链", i+1)
		}
	}
	if got := env.strmContent(t); got != env.baseUL+"/"+env.pc {
		t.Fatalf(".strm 应恒为换链地址，得到 %q", got)
	}
}

// TestRenewUsesPlayerUA：续期/失效重取必须用回写时的播放器 UA（否则签出来的链原播放器 403）。
func TestRenewUsesPlayerUA(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := env.svc.ResolveRedirect(ctx, env.pc, "Infuse/7.6"); err != nil {
			t.Fatal(err)
		}
	}
	env.fake.calls = nil
	// 推到到期前（RenewSkew=10m）。
	env.now = env.now.Add(76*time.Hour - 5*time.Minute)
	res, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if len(env.fake.calls) != 1 || env.fake.calls[0] != "Infuse/7.6" {
		t.Fatalf("续期取链 UA = %v，期望 [Infuse/7.6]", env.fake.calls)
	}
	if res.Action != ActionRewritten && res.Action != ActionUnchanged {
		t.Fatalf("续期动作 = %q", res.Action)
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.Mode != ModeDirect || l.PlayerUA != "Infuse/7.6" {
		t.Fatalf("续期后 link = %+v，应保持 direct 与 player_ua", l)
	}
	if got := env.strmContent(t); !strings.Contains(got, "ua=Infuse/7.6") {
		t.Fatalf("续期后 .strm = %q，应仍是该 UA 的直链", got)
	}
}

// TestRenewSkipsRedirectMode：redirect 模式下没有过期时间，续期应跳过。
func TestRenewSkipsRedirectMode(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(1000 * time.Hour)
	res, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionSkipped || len(env.fake.calls) != 0 {
		t.Fatalf("redirect 模式续期应跳过：action=%q calls=%d", res.Action, len(env.fake.calls))
	}
}

// TestResetToRedirect：人工复位回 302 换链地址（清 UA 学习，保留 multi_ua 标记）。
func TestResetToRedirect(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := env.svc.ResolveRedirect(ctx, env.pc, "Infuse/7.6"); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.svc.ResetToRedirect(ctx, env.item); err != nil {
		t.Fatal(err)
	}
	if got := env.strmContent(t); got != env.baseUL+"/"+env.pc {
		t.Fatalf("复位后 .strm = %q", got)
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.Mode != ModeRedirect || l.PlayerUA != "" || l.PlayerUAHits != 0 {
		t.Fatalf("复位后 link = %+v", l)
	}
}

var _ linkprovider.UAProvider = (*uaFake)(nil)

// TestResolveRedirectSurvivesStrmWriteFailure：.strm 写不下去时降级为 302，不得阻塞播放。
func TestResolveRedirectSurvivesStrmWriteFailure(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(env.root, env.rel)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p, 0o755); err != nil { // 同名目录占位 → WriteAtomic 必失败
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		tr, err := env.svc.ResolveRedirect(ctx, env.pc, "Infuse/7.6")
		if err != nil {
			t.Fatalf("第 %d 次: 写 .strm 失败不应返回错误: %v", i, err)
		}
		if tr.URL == "" {
			t.Fatalf("第 %d 次: 仍应给出可播放直链", i)
		}
		if tr.Writeback || tr.Mode != ModeRedirect {
			t.Fatalf("第 %d 次: 应降级为 redirect，得到 writeback=%v mode=%q", i, tr.Writeback, tr.Mode)
		}
	}
	l, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != ModeRedirect {
		t.Fatalf("link 应记为 redirect，得到 %q", l.Mode)
	}
}
