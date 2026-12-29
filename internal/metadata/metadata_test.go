package metadata

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

func testCard() Card {
	return Card{
		TMDBID: 157336, Kind: "movie", Title: "星际穿越", OriginalTitle: "Interstellar",
		Year: 2014, Overview: "一支探险队穿越虫洞寻找新家园。", Genres: []string{"科幻", "冒险"},
		Language: "en", Country: "US",
		Poster: []byte("\xff\xd8POSTER"), Fanart: []byte("\xff\xd8FANART"),
	}
}

func TestNFOAndLocks(t *testing.T) {
	c := testCard()
	out := string(MovieNFO(c))
	for _, want := range []string{"<title>星际穿越</title>", "<year>2014</year>", "<genre>科幻</genre>", "<tmdbid>157336</tmdbid>"} {
		if !strings.Contains(out, want) {
			t.Errorf("movie.nfo 缺少 %s，得到:\n%s", want, out)
		}
	}
	// 必须是合法 XML
	var v struct {
		Title string `xml:"title"`
		Year  int    `xml:"year"`
	}
	if err := xml.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("movie.nfo 不是合法 XML: %v", err)
	}
	if v.Title != "星际穿越" || v.Year != 2014 {
		t.Errorf("XML 解析结果不对: %+v", v)
	}

	// 字段级锁定：只覆盖被改过的字段
	locked := ApplyLocks(c, map[string]string{
		FieldTitle:  "我改的标题",
		FieldYear:   "2015",
		FieldGenres: "科幻/剧情",
	})
	if locked.Title != "我改的标题" || locked.Year != 2015 || len(locked.Genres) != 2 || locked.Genres[1] != "剧情" {
		t.Errorf("锁定覆盖失败: %+v", locked)
	}
	if locked.Overview != c.Overview || locked.OriginalTitle != "Interstellar" {
		t.Errorf("未锁定的字段不应被改: %+v", locked)
	}
}

func TestWriteDirMovieIdempotentAndNeverEmpty(t *testing.T) {
	root := t.TempDir()
	c := testCard()
	res, err := WriteDir(root, "电影/欧美/星际穿越 (2014)", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 3 {
		t.Errorf("应写入 3 个文件（movie.nfo/poster.jpg/fanart.jpg），得到 %v", res.Written)
	}
	for _, f := range []string{"movie.nfo", "poster.jpg", "fanart.jpg"} {
		if _, err := os.Stat(filepath.Join(root, "电影/欧美/星际穿越 (2014)", f)); err != nil {
			t.Errorf("缺少文件 %s: %v", f, err)
		}
	}
	// 幂等：第二次内容相同 → 不重写
	res2, err := WriteDir(root, "电影/欧美/星际穿越 (2014)", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Written) != 0 || len(res2.Skipped) != 3 {
		t.Errorf("第二次应全部 skipped：written=%v skipped=%v", res2.Written, res2.Skipped)
	}

	// 空标题：绝不写空元数据
	empty := Card{Kind: "movie", Overview: "只有简介"}
	_, err = WriteDir(root, "电影/空卡片", empty, nil)
	if !errors.Is(err, ErrEmptyCard) {
		t.Errorf("空标题应返回 ErrEmptyCard，得到 %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "电影/空卡片")); statErr == nil {
		t.Errorf("空卡片不应创建目录/文件")
	}
}

func TestWriteDirSeriesFiles(t *testing.T) {
	root := t.TempDir()
	c := Card{
		TMDBID: 12345, Kind: "series", Title: "三体", Year: 2023,
		Poster: []byte("P"), Fanart: []byte("F"), Season: 1, Episode: 3, EpisodeTitle: "第三集",
	}
	// 剧集：tvshow/海报写在剧集根目录，分集 nfo 写在 Season 目录（与 .strm 同目录）。
	seriesDir := "剧集/华语/三体 (2023)"
	seasonDir := seriesDir + "/Season 01"
	res, err := Write(root, seriesDir, seasonDir, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, filepath.FromSlash(seriesDir))
	for _, f := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "season01-poster.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("缺少文件 %s: %v（written=%v）", f, err, res.Written)
		}
	}
	b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(seasonDir), "S01E03.nfo"))
	if !strings.Contains(string(b), "<episode>3</episode>") {
		t.Errorf("S01E03.nfo 内容不对:\n%s", b)
	}
}

func newScrapeEnv(t *testing.T) (*store.Store, string, int64) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	id, err := db.InsertMediaItem(context.Background(), store.MediaItem{Kind: "movie", Title: "星际穿越", Year: 2014})
	if err != nil {
		t.Fatal(err)
	}
	// 状态机只允许逐级推进：刮削把「已整理」推进到「已刮削」。
	if err := db.UpdateMediaItemState(context.Background(), id, "已整理", ""); err != nil {
		t.Fatal(err)
	}
	return db, filepath.Join(dir, "lib"), id
}

func TestScrapeWritesFilesAndAdvancesState(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
	svc := NewService(st, fs, Config{Root: root})

	res, err := svc.Scrape(ctx, Request{
		MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone || len(res.Written) != 3 {
		t.Fatalf("刮削结果 = %+v", res)
	}
	mi, _ := st.GetMediaItem(ctx, itemID)
	if mi.State != "已刮削" {
		t.Errorf("media_item 状态 = %q, want 已刮削", mi.State)
	}
	if _, err := os.Stat(filepath.Join(root, "电影/欧美/星际穿越 (2014)", "movie.nfo")); err != nil {
		t.Errorf("movie.nfo 未落地: %v", err)
	}
}

func TestScrapeLanguageFallback(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	zh := Card{TMDBID: 1, Kind: "movie", Title: "中文标题", Year: 2020} // 缺简介/类型 → 触发回退
	en := Card{TMDBID: 1, Kind: "movie", Title: "English Title", Year: 2020, Overview: "EN overview", Genres: []string{"Sci-Fi"}}
	fs := &FakeScraper{Cards: map[int64]Card{1: zh}, ENCards: map[int64]Card{1: en}}
	svc := NewService(st, fs, Config{Root: root})

	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 1, Kind: "movie", DirRel: "电影/未分类/中文标题 (2020)"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone {
		t.Fatalf("res = %+v", res)
	}
	if len(fs.Calls) != 2 || fs.Calls[0] != LangZhCN || fs.Calls[1] != LangEnUS {
		t.Errorf("应 zh-CN 后回退 en-US，调用 = %v", fs.Calls)
	}
	b, _ := os.ReadFile(filepath.Join(root, "电影/未分类/中文标题 (2020)", "movie.nfo"))
	s := string(b)
	if !strings.Contains(s, "<title>中文标题</title>") || !strings.Contains(s, "EN overview") {
		t.Errorf("回退合并结果不对:\n%s", s)
	}
}

func TestScrapeLockedFieldKept(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	if err := st.UpsertLockedField(ctx, store.LockedField{MediaItemID: itemID, Field: FieldTitle, Value: "人工改的标题"}); err != nil {
		t.Fatal(err)
	}
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
	svc := NewService(st, fs, Config{Root: root})
	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)"})
	if err != nil || res.State != StateDone {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "电影/欧美/星际穿越 (2014)", "movie.nfo"))
	if !strings.Contains(string(b), "<title>人工改的标题</title>") {
		t.Errorf("锁定字段应覆盖自动值:\n%s", b)
	}
	if !strings.Contains(string(b), "<originaltitle>Interstellar</originaltitle>") {
		t.Errorf("未锁定字段应保留自动值:\n%s", b)
	}
}

func TestScrapeMissingWritesMetadataMissing(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{}}
	svc := NewService(st, fs, Config{Root: root})
	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 999, Kind: "movie", DirRel: "电影/未分类/无"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateMissing {
		t.Errorf("state = %q, want missing", res.State)
	}
	if n, _ := st.CountMetadataMissing(ctx); n != 1 {
		t.Errorf("metadata_missing 数量 = %d", n)
	}
	mi, _ := st.GetMediaItem(ctx, itemID)
	if mi.State != "已刮削" {
		t.Errorf("未命中也算已刮削（BR-4 §9），state = %q", mi.State)
	}
	if _, err := os.Stat(filepath.Join(root, "电影/未分类/无")); err == nil {
		t.Errorf("未命中不得写出任何文件/目录")
	}
}

func TestScrapeSuspendAndResume(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{
		Cards: map[int64]Card{157336: testCard()},
		Err:   ErrNetwork,
	}
	svc := NewService(st, fs, Config{Root: root})
	req := Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)"}

	res, err := svc.Scrape(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateSuspendedNetwork || !res.Alerted {
		t.Fatalf("第一次出网不可达应挂起并告警一次: %+v", res)
	}
	if !svc.Suspended() || len(svc.Queue()) != 1 {
		t.Errorf("应挂起且队列有 1 条: suspended=%v queue=%d", svc.Suspended(), len(svc.Queue()))
	}
	if _, err := os.Stat(filepath.Join(root, "电影/欧美/星际穿越 (2014)")); err == nil {
		t.Errorf("出网不可达不得写任何文件")
	}
	mi, _ := st.GetMediaItem(ctx, itemID)
	if mi.State == "已刮削" {
		t.Errorf("挂起不应推进状态")
	}

	// 挂起期间再来一条：不再重复告警
	item2, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "另一个"})
	res2, err := svc.Scrape(ctx, Request{MediaItemID: item2, TMDBID: 1, Kind: "movie", DirRel: "电影/未分类/另一个"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != StateSuspendedNetwork || res2.Alerted {
		t.Errorf("挂起期间应只告警一次: %+v", res2)
	}
	if len(svc.Queue()) != 2 {
		t.Errorf("队列应有 2 条: %d", len(svc.Queue()))
	}

	// 出网恢复 → 自动续跑
	fs.Err = nil
	n, err := svc.Resume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("恢复后应处理 2 条，得到 %d", n)
	}
	if svc.Suspended() || len(svc.Queue()) != 0 {
		t.Errorf("恢复后应解除挂起: suspended=%v queue=%d", svc.Suspended(), len(svc.Queue()))
	}
	if _, err := os.Stat(filepath.Join(root, "电影/欧美/星际穿越 (2014)", "movie.nfo")); err != nil {
		t.Errorf("续跑后应写出 movie.nfo: %v", err)
	}
}
