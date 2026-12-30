package library

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// makeDirect 通过 UA 学习把条目推进到 direct 模式（同一 UA 连播两次）。
func makeDirect(t *testing.T, env *playEnv, pc string) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if _, err := env.svc.ResolveRedirect(context.Background(), pc, "Infuse/7.6"); err != nil {
			t.Fatalf("ResolveRedirect 第 %d 次: %v", i+1, err)
		}
	}
}

// TestResetDirectToRedirectBatch：direct 条目批量重置回 redirect（.strm 内容 + strm_link 字段），
// 不调 115；重置后 Renew 不再把它当 direct 续期；/play 逻辑仍可 302。
func TestResetDirectToRedirectBatch(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	makeDirect(t, env, env.pc)

	l, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != ModeDirect || l.PlayerUA != "Infuse/7.6" || l.PlayerUAHits != 2 || l.ExpiresAt == "" {
		t.Fatalf("前置条件：应已回写 direct，得到 %+v", l)
	}
	if got := env.strmContent(t); !strings.Contains(got, "ua=Infuse/7.6") {
		t.Fatalf("前置条件：.strm 应是直链，得到 %q", got)
	}
	callsBefore := len(env.fake.calls)

	res, err := env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 1 || res.Reset != 1 || res.Written != 1 || res.Failed != 0 {
		t.Fatalf("重置统计 = %+v，期望 candidates=1 reset=1 written=1 failed=0", res)
	}
	if len(env.fake.calls) != callsBefore {
		t.Fatalf("重置不得调 115：calls %d → %d", callsBefore, len(env.fake.calls))
	}

	wantTarget := env.baseUL + "/" + env.pc
	if got := env.strmContent(t); got != wantTarget {
		t.Fatalf("重置后 .strm = %q，期望 %q", got, wantTarget)
	}
	l2, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Mode != ModeRedirect || l2.PlayerUA != "" || l2.PlayerUAHits != 0 || l2.MultiUA {
		t.Fatalf("重置后 link = %+v，期望 redirect + 清空 UA 学习", l2)
	}
	if l2.ExpiresAt != "" || l2.URL != wantTarget || l2.URLHash != strm.URLHash(wantTarget) {
		t.Fatalf("重置后 link url/expires 不对：%+v", l2)
	}
	if l2.CheckResult != "ok" || l2.FailureKind != "" || l2.RawError != "" {
		t.Fatalf("重置后 link 检测字段不对：%+v", l2)
	}

	// 巡检续期：redirect 模式即使时间推到原 expires_at 之后也直接 skipped、不取链。
	env.now = env.now.Add(1000 * 60 * 60)
	callsBefore = len(env.fake.calls)
	rr, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if rr.Action != ActionSkipped {
		t.Fatalf("重置后续期 action = %q，期望 skipped", rr.Action)
	}
	if len(env.fake.calls) != callsBefore {
		t.Fatalf("重置后续期不得调 115：calls %d → %d", callsBefore, len(env.fake.calls))
	}

	// 播放链路仍可 302：ResolveRedirect 按当次 UA 取链，mode=redirect、不回写（hits=1）。
	tr, err := env.svc.ResolveRedirect(ctx, env.pc, "Chrome/131")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Mode != ModeRedirect || tr.Writeback || !strings.Contains(tr.URL, "ua=Chrome/131") {
		t.Fatalf("重置后 ResolveRedirect = %+v", tr)
	}
}

// TestResetDirectToRedirectIdempotent：重复执行无变化；.strm 已是换链地址时不重写。
func TestResetDirectToRedirectIdempotent(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	makeDirect(t, env, env.pc)
	callsBefore := len(env.fake.calls)

	// 把 .strm 预先改成换链地址（模拟 .strm 已正确但 strm_link 仍是 direct 的不一致态）。
	wantTarget := env.baseUL + "/" + env.pc
	if _, err := strm.WriteAtomic(env.root, env.rel, wantTarget); err != nil {
		t.Fatal(err)
	}
	res, err := env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reset != 1 || res.Written != 0 || res.Unchanged != 1 || res.Failed != 0 {
		t.Fatalf("统计 = %+v，期望 reset=1 written=0 unchanged=1", res)
	}
	if got := env.strmContent(t); got != wantTarget {
		t.Fatalf(".strm = %q", got)
	}

	// 第二次执行：已无 direct 条目，无写入、无 115 调用。
	res, err = env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 0 || res.Reset != 0 || res.Written != 0 || res.Failed != 0 {
		t.Fatalf("重复执行统计 = %+v，期望全 0", res)
	}
	if len(env.fake.calls) != callsBefore {
		t.Fatalf("重复执行不得调 115：calls %d → %d", callsBefore, len(env.fake.calls))
	}
	// 按 pickcode 重复执行同样无操作。
	res, err = env.svc.ResetDirectToRedirect(ctx, env.pc)
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 0 || res.Reset != 0 {
		t.Fatalf("按 pickcode 重复执行统计 = %+v，期望全 0", res)
	}
}

// TestResetDirectToRedirectFilterByPickcode：--pickcode 只重置指定条目，其余 direct 不动。
func TestResetDirectToRedirectFilterByPickcode(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	rel2, err := strm.MovieRelPath("科幻", "第二部", 2020, 0, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	const pc2 = "pc-second-item"
	id2, err := env.st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "第二部", Year: 2020,
		P115FileID: "f-second", P115Pickcode: pc2,
		P115Path: "/电影/科幻/y.mkv", StrmRelPath: rel2, Category: "科幻", State: StateScraped,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.Index(ctx, id2, 2); err != nil {
		t.Fatal(err)
	}
	makeDirect(t, env, env.pc)
	makeDirect(t, env, pc2)

	// 只重置 pc2。
	res, err := env.svc.ResetDirectToRedirect(ctx, pc2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 1 || res.Reset != 1 || res.Written != 1 {
		t.Fatalf("按 pickcode 统计 = %+v", res)
	}
	l2, _ := env.st.GetStrmLink(ctx, id2)
	if l2.Mode != ModeRedirect {
		t.Fatalf("id2 应已重置为 redirect，得到 %q", l2.Mode)
	}
	l1, _ := env.st.GetStrmLink(ctx, env.item)
	if l1.Mode != ModeDirect {
		t.Fatalf("id1 应保持 direct，得到 %q", l1.Mode)
	}
	b1, err := os.ReadFile(filepath.Join(env.root, filepath.FromSlash(env.rel)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b1), "ua=Infuse/7.6") {
		t.Fatalf("id1 的 .strm 不应被改写，得到 %q", string(b1))
	}
	b2, err := os.ReadFile(filepath.Join(env.root, filepath.FromSlash(rel2)))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b2)); got != env.baseUL+"/"+pc2 {
		t.Fatalf("id2 的 .strm 应已重置，得到 %q", got)
	}

	// 剩余条目全量重置。
	res, err = env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 1 || res.Reset != 1 {
		t.Fatalf("全量重置统计 = %+v，期望只剩 id1", res)
	}
	l1, _ = env.st.GetStrmLink(ctx, env.item)
	if l1.Mode != ModeRedirect {
		t.Fatalf("id1 应已重置为 redirect，得到 %q", l1.Mode)
	}

	// 不存在的 pickcode → sql.ErrNoRows（CLI 据此报错）。
	if _, err := env.svc.ResetDirectToRedirect(ctx, "no-such-pickcode"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在 pickcode 的错误 = %v，期望 sql.ErrNoRows", err)
	}
}

// TestResetDirectToRedirectNoDirect：没有 direct 条目时是空操作（无错误、无写入）。
func TestResetDirectToRedirectNoDirect(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	callsBefore := len(env.fake.calls)
	res, err := env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 0 || res.Reset != 0 || res.Written != 0 || res.Failed != 0 {
		t.Fatalf("无 direct 条目统计 = %+v，期望全 0", res)
	}
	if len(env.fake.calls) != callsBefore {
		t.Fatalf("不得调 115：calls %d → %d", callsBefore, len(env.fake.calls))
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.Mode != ModeRedirect {
		t.Fatalf("redirect 条目不应被改动，mode=%q", l.Mode)
	}
}

// TestResetDirectToRedirectPreservesMultiUA：multi_ua 按既有 ResetToRedirect 语义保留（防回写）。
func TestResetDirectToRedirectPreservesMultiUA(t *testing.T) {
	env := newPlayEnv(t)
	ctx := context.Background()
	if _, err := env.svc.Index(ctx, env.item, 1); err != nil {
		t.Fatal(err)
	}
	const directURL = "https://cdn.example.invalid/oss/direct.mkv?t=1"
	if _, err := strm.WriteAtomic(env.root, env.rel, directURL); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: env.item, FileID: "2487351124349156945", Pickcode: env.pc,
		Mode: ModeDirect, PlayerUA: "Infuse/7.6", PlayerUAHits: 2, MultiUA: true,
		URL: directURL, URLHash: strm.URLHash(directURL),
		IssuedAt: env.now.Format("2006-01-02T15:04:05Z07:00"), ExpiresAt: "2026-12-31T12:00:00Z",
		CheckResult: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := env.svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reset != 1 || res.Written != 1 {
		t.Fatalf("统计 = %+v", res)
	}
	l, err := env.st.GetStrmLink(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != ModeRedirect || l.PlayerUA != "" || l.PlayerUAHits != 0 {
		t.Fatalf("link = %+v，应清 UA 学习", l)
	}
	if !l.MultiUA {
		t.Fatal("multi_ua 应保留")
	}
	if l.ExpiresAt != "" {
		t.Fatalf("expires_at 应清空，得到 %q", l.ExpiresAt)
	}
	if got := env.strmContent(t); got != env.baseUL+"/"+env.pc {
		t.Fatalf(".strm = %q", got)
	}
}
