package library

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/store"
)

// fakeLister 是假 115 列目录实现：按 cid 返回条目，并记录每个 cid 被列了几次。
type fakeLister struct {
	dirs   map[string][]PickcodeEntry
	calls  map[string]int
	failOn map[string]error
	onList func(cid string)
}

func newFakeLister() *fakeLister {
	return &fakeLister{
		dirs:   map[string][]PickcodeEntry{},
		calls:  map[string]int{},
		failOn: map[string]error{},
	}
}

func (f *fakeLister) ListDir(ctx context.Context, cookie, cid string) ([]PickcodeEntry, error) {
	f.calls[cid]++
	if f.onList != nil {
		f.onList(cid)
	}
	if err, ok := f.failOn[cid]; ok {
		return nil, err
	}
	return f.dirs[cid], nil
}

// backfillEnv 是回填测试环境：库 + 服务 + 假 lister。
type backfillEnv struct {
	st     *store.Store
	svc    *Service
	lister *fakeLister
	items  []int64
}

func newBackfillEnv(t *testing.T) *backfillEnv {
	t.Helper()
	// 回填是批量 115 调用，测试里不限速（生产用 backfillLimiterCfg 默认值）。
	old := backfillLimiterCfg
	backfillLimiterCfg = ratelimit.Config{
		MinGap:      0,
		Jitter:      0,
		BackoffBase: time.Millisecond,
		BackoffMax:  5 * time.Millisecond,
	}
	t.Cleanup(func() { backfillLimiterCfg = old })

	st, err := store.Open(filepath.Join(t.TempDir(), "backfill.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(st, linkprovider.NewFake(linkprovider.FakeScript{URL: "https://x.invalid/a"}), Config{
		Root: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &backfillEnv{st: st, svc: svc, lister: newFakeLister()}
}

// addItem 插入一条已刮削条目 + 一条 done 的整理任务（target_path 即 115 侧相对路径）。
func (e *backfillEnv) addItem(t *testing.T, title, targetPath string) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := e.st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "episode", Title: title, State: StateScraped,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.InsertOrganizeTask(ctx, store.OrganizeTask{
		MediaItemID: id, SrcPath: "待整理/" + title + ".mp4", State: "done", TargetPath: targetPath,
	}); err != nil {
		t.Fatal(err)
	}
	e.items = append(e.items, id)
	return id
}

// TestBackfillPickcodesMultiDirs 覆盖：10 条条目、3 个目录 → 全部命中，且同目录只列一次。
func TestBackfillPickcodesMultiDirs(t *testing.T) {
	env := newBackfillEnv(t)
	// 目录树：100 → 剧集(200) → A(201) → Season 01(202) / Season 02(203)；100 → 电影(300) → B(301)。
	env.lister.dirs["100"] = []PickcodeEntry{
		{ID: "200", Name: "剧集", IsDir: true},
		{ID: "300", Name: "电影", IsDir: true},
	}
	env.lister.dirs["200"] = []PickcodeEntry{{ID: "201", Name: "A", IsDir: true}}
	env.lister.dirs["201"] = []PickcodeEntry{
		{ID: "202", Name: "Season 01", IsDir: true},
		{ID: "203", Name: "Season 02", IsDir: true},
	}
	env.lister.dirs["202"] = []PickcodeEntry{
		{ID: "f-201", Name: "A - S01E01.mp4", PickCode: "pc-201"},
		{ID: "f-202", Name: "A - S01E02.mp4", PickCode: "pc-202"},
		{ID: "f-203", Name: "A - S01E03.mp4", PickCode: "pc-203"},
		{ID: "f-204", Name: "A - S01E04.mp4", PickCode: "pc-204"},
	}
	env.lister.dirs["203"] = []PickcodeEntry{
		{ID: "f-301", Name: "A - S02E01.mp4", PickCode: "pc-301"},
		{ID: "f-302", Name: "A - S02E02.mp4", PickCode: "pc-302"},
		{ID: "f-303", Name: "A - S02E03.mp4", PickCode: "pc-303"},
	}
	env.lister.dirs["300"] = []PickcodeEntry{{ID: "301", Name: "B", IsDir: true}}
	env.lister.dirs["301"] = []PickcodeEntry{
		{ID: "f-401", Name: "B (2020) - 1080p.mp4", PickCode: "pc-401"},
		{ID: "f-402", Name: "B (2020) - 2160p.mp4", PickCode: "pc-402"},
		{ID: "f-403", Name: "B (2020) - 720p.mp4", PickCode: "pc-403"},
	}

	want := map[string]string{}
	for i := 1; i <= 4; i++ {
		name := "A - S01E0" + string(rune('0'+i)) + ".mp4"
		env.addItem(t, name, "剧集/A/Season 01/"+name)
		want[name] = "pc-20" + string(rune('0'+i))
	}
	for i := 1; i <= 3; i++ {
		name := "A - S02E0" + string(rune('0'+i)) + ".mp4"
		env.addItem(t, name, "剧集/A/Season 02/"+name)
		want[name] = "pc-30" + string(rune('0'+i))
	}
	for i := 1; i <= 3; i++ {
		name := "B (2020) - " + []string{"1080p", "2160p", "720p"}[i-1] + ".mp4"
		env.addItem(t, name, "电影/B/"+name)
		want[name] = "pc-40" + string(rune('0'+i))
	}

	res, err := env.svc.BackfillPickcodes(context.Background(), env.lister, "cookie", "100", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 10 || res.Matched != 10 || res.Updated != 10 || res.Failed != 0 || res.Skipped != 0 {
		t.Fatalf("回填统计不对: %+v", res)
	}
	// 每个目录只列一次（10 条 / 3 个叶子目录 → 目录数级别的调用量）。
	for cid, n := range env.lister.calls {
		if n != 1 {
			t.Fatalf("目录 %s 被列了 %d 次，应为 1 次", cid, n)
		}
	}
	if len(env.lister.calls) != 7 {
		t.Fatalf("期望 7 个目录被列（100/200/201/202/203/300/301），实际 %d: %v", len(env.lister.calls), env.lister.calls)
	}

	ctx := context.Background()
	for _, id := range env.items {
		m, err := env.st.GetMediaItem(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if m.P115Pickcode == "" || m.P115FileID == "" {
			t.Fatalf("条目 %d 未回填: %+v", id, m)
		}
		if m.State != StateScraped {
			t.Fatalf("回填不应改状态: %+v", m)
		}
		// 回填不建 strm_link。
		if _, err := env.st.GetStrmLink(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("回填不应创建 strm_link: %v", err)
		}
	}
	// pickcode 与文件名一一对应。
	for _, id := range env.items {
		m, _ := env.st.GetMediaItem(ctx, id)
		if want[m.Title] == "" || m.P115Pickcode != want[m.Title] {
			t.Fatalf("条目 %d pickcode 不对: title=%q pc=%q", id, m.Title, m.P115Pickcode)
		}
	}
}

// TestBackfillPickcodesMissAndSkip 覆盖：未命中计入失败、已有 pickcode 跳过、单条失败不中断整批。
func TestBackfillPickcodesMissAndSkip(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{{ID: "200", Name: "剧集", IsDir: true}}
	env.lister.dirs["200"] = []PickcodeEntry{
		{ID: "f-1", Name: "命中.mp4", PickCode: "pc-1"},
		{ID: "f-2", Name: "缺pick.mp4"},
	}

	hit := env.addItem(t, "命中.mp4", "剧集/命中.mp4")
	noPick := env.addItem(t, "缺pick.mp4", "剧集/缺pick.mp4")
	miss := env.addItem(t, "不存在.mp4", "剧集/不存在.mp4")

	// 已有 pickcode 的条目不该被扫描（store 查询就过滤掉）。
	ctx := context.Background()
	pre, err := env.st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "episode", Title: "已有", State: StateScraped, P115Pickcode: "pc-pre",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.InsertOrganizeTask(ctx, store.OrganizeTask{
		MediaItemID: pre, SrcPath: "待整理/已有.mp4", State: "done", TargetPath: "剧集/命中.mp4",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := env.svc.BackfillPickcodes(ctx, env.lister, "cookie", "100", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 3 || res.Matched != 1 || res.Updated != 1 || res.Failed != 2 {
		t.Fatalf("回填统计不对: %+v", res)
	}
	m, _ := env.st.GetMediaItem(ctx, hit)
	if m.P115Pickcode != "pc-1" || m.P115FileID != "f-1" {
		t.Fatalf("命中条目回填不对: %+v", m)
	}
	m, _ = env.st.GetMediaItem(ctx, noPick)
	if m.P115Pickcode != "" {
		t.Fatalf("无 pickcode 的文件不应回填: %+v", m)
	}
	m, _ = env.st.GetMediaItem(ctx, miss)
	if m.P115Pickcode != "" {
		t.Fatalf("未命中条目不应回填: %+v", m)
	}
	m, _ = env.st.GetMediaItem(ctx, pre)
	if m.P115Pickcode != "pc-pre" {
		t.Fatalf("已有 pickcode 的条目不应被改动: %+v", m)
	}
}

// TestBackfillPickcodesMatchesOriginalFileName 覆盖真机形态：
// BR-3 只规范「目录 + 中枢侧命名」，115 侧文件**保留原名**，所以 target_path 的
// 规范名在 115 上对不上，必须用 src_path 的原始名命中。
func TestBackfillPickcodesMatchesOriginalFileName(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{{ID: "200", Name: "剧集", IsDir: true}}
	env.lister.dirs["200"] = []PickcodeEntry{
		{ID: "f-1", Name: "坑王驾到第4季(20191005)人间正道（四）再遇有缘人.mp4", PickCode: "pc-orig"},
	}
	ctx := context.Background()
	id, err := env.st.InsertMediaItem(ctx, store.MediaItem{Kind: "episode", Title: "坑王驾到", State: StateScraped})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.InsertOrganizeTask(ctx, store.OrganizeTask{
		MediaItemID: id,
		SrcPath:     "待整理/S04/坑王驾到第4季(20191005)人间正道（四）再遇有缘人.mp4",
		State:       "done",
		TargetPath:  "剧集/坑王驾到 (2016) {tmdbid=74747}/坑王驾到 (2016) - S04E30.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	// 目录按 target_path 的目录部分走（文件已被移动到分类后的目录）。
	env.lister.dirs["200"] = append(env.lister.dirs["200"], PickcodeEntry{ID: "201", Name: "坑王驾到 (2016) {tmdbid=74747}", IsDir: true})
	env.lister.dirs["201"] = []PickcodeEntry{
		{ID: "f-1", Name: "坑王驾到第4季(20191005)人间正道（四）再遇有缘人.mp4", PickCode: "pc-orig"},
	}
	res, err := env.svc.BackfillPickcodes(ctx, env.lister, "cookie", "100", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Matched != 1 || res.Updated != 1 || res.Failed != 0 {
		t.Fatalf("回填统计不对: %+v", res)
	}
	m, _ := env.st.GetMediaItem(ctx, id)
	if m.P115Pickcode != "pc-orig" || m.P115FileID != "f-1" {
		t.Fatalf("按原始名命中后回填不对: %+v", m)
	}
}

// TestBackfillPickcodesSkipWhenAlreadyFilled 覆盖：回填过程中条目被别处填上 → 计入跳过而非覆盖。
func TestBackfillPickcodesSkipWhenAlreadyFilled(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{{ID: "f-1", Name: "a.mp4", PickCode: "pc-1"}}

	id := env.addItem(t, "a.mp4", "a.mp4")
	ctx := context.Background()
	// 列目录时模拟并发回填（别的进程先写入了 pickcode）。
	env.lister.onList = func(cid string) {
		if cid == "100" {
			_ = env.st.UpdateMediaItemPickcode(ctx, id, "pc-other")
		}
	}
	res, err := env.svc.BackfillPickcodes(ctx, env.lister, "cookie", "100", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 0 || res.Skipped != 1 {
		t.Fatalf("期望跳过 1 条: %+v", res)
	}
	m, _ := env.st.GetMediaItem(ctx, id)
	if m.P115Pickcode != "pc-other" {
		t.Fatalf("不应覆盖已有 pickcode: %+v", m)
	}
}

// TestBackfillPickcodesListErrorContinues 覆盖：列目录失败 → 该条计入失败并继续处理下一条。
func TestBackfillPickcodesListErrorContinues(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{{ID: "f-1", Name: "a.mp4", PickCode: "pc-1"}}
	env.lister.failOn["100"] = errors.New("115 列目录失败")

	env.addItem(t, "a.mp4", "a.mp4")
	res, err := env.svc.BackfillPickcodes(context.Background(), env.lister, "cookie", "100", 0)
	if err != nil {
		t.Fatalf("单条失败不应整体失败: %v", err)
	}
	if res.Scanned != 1 || res.Failed != 1 || res.Updated != 0 {
		t.Fatalf("回填统计不对: %+v", res)
	}
}

// TestBackfillPickcodesCtxCancel 覆盖：ctx 取消 → 立即返回已完成的统计。
func TestBackfillPickcodesCtxCancel(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{{ID: "200", Name: "剧集", IsDir: true}}
	env.lister.dirs["200"] = []PickcodeEntry{{ID: "201", Name: "A", IsDir: true}}
	env.lister.dirs["201"] = []PickcodeEntry{
		{ID: "202", Name: "Season 01", IsDir: true},
		{ID: "203", Name: "Season 02", IsDir: true},
	}
	env.lister.dirs["202"] = []PickcodeEntry{
		{ID: "f-1", Name: "A - S01E01.mp4", PickCode: "pc-1"},
		{ID: "f-2", Name: "A - S01E02.mp4", PickCode: "pc-2"},
		{ID: "f-3", Name: "A - S01E03.mp4", PickCode: "pc-3"},
	}
	env.lister.dirs["203"] = []PickcodeEntry{{ID: "f-2", Name: "A - S02E01.mp4", PickCode: "pc-2"}}
	for i := 1; i <= 3; i++ {
		env.addItem(t, "A - S01E0"+string(rune('0'+i))+".mp4", "剧集/A/Season 01/A - S01E0"+string(rune('0'+i))+".mp4")
	}
	for i := 1; i <= 3; i++ {
		env.addItem(t, "A - S02E0"+string(rune('0'+i))+".mp4", "剧集/A/Season 02/A - S02E0"+string(rune('0'+i))+".mp4")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.lister.onList = func(cid string) {
		if cid == "203" {
			cancel()
		}
	}
	res, err := env.svc.BackfillPickcodes(ctx, env.lister, "cookie", "100", 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 ctx.Canceled，实际 %v", err)
	}
	if res.Updated != 3 {
		t.Fatalf("取消前已完成 3 条，实际 %+v", res)
	}
}

// TestBackfillPickcodesLimit 覆盖：limit 限制扫描条目数。
func TestBackfillPickcodesLimit(t *testing.T) {
	env := newBackfillEnv(t)
	env.lister.dirs["100"] = []PickcodeEntry{
		{ID: "f-1", Name: "a.mp4", PickCode: "pc-1"},
		{ID: "f-2", Name: "b.mp4", PickCode: "pc-2"},
	}
	env.addItem(t, "a.mp4", "a.mp4")
	env.addItem(t, "b.mp4", "b.mp4")

	res, err := env.svc.BackfillPickcodes(context.Background(), env.lister, "cookie", "100", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 1 || res.Updated != 1 {
		t.Fatalf("limit=1 应只处理 1 条: %+v", res)
	}
}

// TestSplitTargetPath 覆盖路径拆分。
func TestSplitTargetPath(t *testing.T) {
	cases := []struct {
		in, dir, name string
	}{
		{"电视剧/综艺/剧 (2016) {tmdbid=74747}/Season 04/剧 (2016) - S04E05.mp4",
			"电视剧/综艺/剧 (2016) {tmdbid=74747}/Season 04", "剧 (2016) - S04E05.mp4"},
		{"a.mp4", "", "a.mp4"},
		{"/电影/科幻/x.mkv", "电影/科幻", "x.mkv"},
	}
	for _, c := range cases {
		dir, name := splitTargetPath(c.in)
		if dir != c.dir || name != c.name {
			t.Fatalf("splitTargetPath(%q) = (%q, %q)，期望 (%q, %q)", c.in, dir, name, c.dir, c.name)
		}
	}
}
