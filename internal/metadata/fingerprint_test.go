package metadata

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"pandanexus/internal/store"
)

// seriesCard 造一张剧集卡片：带海报/背景/logo/一张剧照/一张演员头像。
// 落地后剧集根目录共 8 个文件（tvshow.nfo、poster.jpg、season01-poster.jpg、
// fanart.jpg、S01E01.nfo、clearlogo.png、fanart_2.jpg、person/演员甲.jpg）。
func seriesCard(season, episode int) Card {
	return Card{
		Kind: "series", TMDBID: 74747, Title: "测试剧", OriginalTitle: "Test Show",
		Year: 2016, Overview: "一部用于验证聚合写盘的测试剧。", Language: "zh",
		Country: "CN", Genres: []string{"喜剧"},
		Season: season, Episode: episode,
		Poster: []byte("poster-bytes"),
		Fanart: []byte("fanart-bytes"),
		Logo:   Asset{Name: "clearlogo.png", Data: []byte("logo-bytes")},
		Stills: []Asset{{Name: "fanart_2.jpg", Data: []byte("still-bytes")}},
		PersonImages: []Asset{
			{Dir: "person", Name: "演员甲.jpg", Data: []byte("face-bytes")},
		},
	}
}

// TestSeriesLevelFilesAggregatedPerShow 同一剧的多个分集连写时，剧集级文件只读盘一次。
//
// 这是 BR-4 的聚合写盘口径：分集建模是「每集一个 media_item」，若不聚合，同一部剧的
// 每个分集都会把剧集根目录的 nfo/海报/剧照/logo/演员头像读盘比对一遍。
func TestSeriesLevelFilesAggregatedPerShow(t *testing.T) {
	root := t.TempDir()
	fc := NewFingerprintCache()
	dirRel := "电视剧/综艺/测试剧 (2016)"

	// 第一集：全部文件首次落盘。
	if _, err := WriteWithCache(root, dirRel, "", seriesCard(1, 1), nil, fc); err != nil {
		t.Fatalf("第一集落盘失败: %v", err)
	}
	h1, m1 := fc.Stats()
	if h1 != 0 || m1 != 8 {
		t.Fatalf("第一集应写入 8 个文件且无命中，实际 hits=%d misses=%d", h1, m1)
	}

	// 第二集：剧集级 7 个文件应命中（零读盘），只有新的分集 nfo 需要读盘。
	res, err := WriteWithCache(root, dirRel, "", seriesCard(1, 2), nil, fc)
	if err != nil {
		t.Fatalf("第二集落盘失败: %v", err)
	}
	h2, m2 := fc.Stats()
	if got := h2 - h1; got != 7 {
		t.Errorf("第二集的剧集级文件命中数 = %d, want 7", got)
	}
	if got := m2 - m1; got != 1 {
		t.Errorf("第二集只应读盘 1 次（新的分集 nfo），实际 %d 次", got)
	}
	// 剧集级文件在结果里应算「跳过」，分集 nfo 算「写入」。
	if !containsStr(res.Written, "Season 01/S01E02.nfo") {
		t.Errorf("第二集应写入 Season 01/S01E02.nfo，实际写入=%v", res.Written)
	}
	for _, name := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "fanart_2.jpg"} {
		if !containsStr(res.Skipped, name) {
			t.Errorf("剧集级文件 %s 应记为跳过，实际跳过=%v", name, res.Skipped)
		}
	}

	// 落盘结果正确：剧集级文件与两集的 nfo 都在。
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	for _, name := range []string{"tvshow.nfo", "poster.jpg", "season01-poster.jpg", "fanart.jpg",
		"clearlogo.png", "fanart_2.jpg", filepath.Join("person", "演员甲.jpg")} {
		if !fileExists(filepath.Join(dir, name)) {
			t.Errorf("缺少文件 %s", name)
		}
	}
	for _, name := range []string{"S01E01.nfo", "S01E02.nfo"} {
		if !fileExists(filepath.Join(dir, filepath.FromSlash("Season 01"), name)) {
			t.Errorf("缺少分集 nfo %s", name)
		}
	}
}

// TestFingerprintStillUpdatesWhenContentChanges 内容变了照样更新（不能因为聚合而漏更新）。
func TestFingerprintStillUpdatesWhenContentChanges(t *testing.T) {
	root := t.TempDir()
	fc := NewFingerprintCache()
	dirRel := "电视剧/综艺/测试剧 (2016)"

	c := seriesCard(1, 1)
	if _, err := WriteWithCache(root, dirRel, "", c, nil, fc); err != nil {
		t.Fatalf("首写失败: %v", err)
	}
	// TMDB 更新了海报内容。
	c2 := seriesCard(1, 2)
	c2.Poster = []byte("poster-bytes-v2")
	res, err := WriteWithCache(root, dirRel, "", c2, nil, fc)
	if err != nil {
		t.Fatalf("二次写失败: %v", err)
	}
	if !containsStr(res.Written, "poster.jpg") {
		t.Errorf("海报内容变了应重写，实际写入=%v", res.Written)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dirRel), "poster.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "poster-bytes-v2" {
		t.Errorf("海报内容未更新: %q", string(got))
	}
}

// TestFingerprintCorrectsExternalEdit 磁盘被外部手改时仍会被纠正回我们写的版本。
func TestFingerprintCorrectsExternalEdit(t *testing.T) {
	root := t.TempDir()
	fc := NewFingerprintCache()
	dirRel := "电视剧/综艺/测试剧 (2016)"

	if _, err := WriteWithCache(root, dirRel, "", seriesCard(1, 1), nil, fc); err != nil {
		t.Fatalf("首写失败: %v", err)
	}
	poster := filepath.Join(root, filepath.FromSlash(dirRel), "poster.jpg")
	if err := os.WriteFile(poster, []byte("外部手改内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteWithCache(root, dirRel, "", seriesCard(1, 2), nil, fc); err != nil {
		t.Fatalf("二次写失败: %v", err)
	}
	got, err := os.ReadFile(poster)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "poster-bytes" {
		t.Errorf("外部改动应被纠正回原内容，实际 %q", string(got))
	}
}

// TestWriteWithoutCacheKeepsReadEveryTime 不传缓存时行为与原来一致（每次读盘比对）。
func TestWriteWithoutCacheKeepsReadEveryTime(t *testing.T) {
	root := t.TempDir()
	dirRel := "电视剧/综艺/测试剧 (2016)"
	if _, err := Write(root, dirRel, "", seriesCard(1, 1), nil); err != nil {
		t.Fatalf("首写失败: %v", err)
	}
	res, err := Write(root, dirRel, "", seriesCard(1, 2), nil)
	if err != nil {
		t.Fatalf("二次写失败: %v", err)
	}
	if !containsStr(res.Written, "Season 01/S01E02.nfo") {
		t.Errorf("分集 nfo 应写入，实际=%v", res.Written)
	}
	if !containsStr(res.Skipped, "tvshow.nfo") {
		t.Errorf("剧集级 nfo 内容相同应跳过，实际=%v", res.Skipped)
	}
}

// TestServiceAggregatesSeriesWrites 服务层应把指纹缓存传给写盘（同一剧多集只写一次）。
func TestServiceAggregatesSeriesWrites(t *testing.T) {
	root := t.TempDir()
	sc := &FakeScraper{Cards: map[int64]Card{
		74747: {
			Kind: "series", TMDBID: 74747, Title: "测试剧", Year: 2016,
			Overview: "一部用于验证聚合写盘的测试剧。", Genres: []string{"喜剧"},
			Poster: []byte("poster-bytes"), Fanart: []byte("fanart-bytes"),
			Logo: Asset{Name: "clearlogo.png", Data: []byte("logo-bytes")},
		},
	}}
	db, err := store.Open(filepath.Join(t.TempDir(), "agg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc := NewService(db, sc, Config{Root: root})
	dirRel := "电视剧/综艺/测试剧 (2016)"

	for ep := 1; ep <= 3; ep++ {
		itemID, err := db.InsertMediaItem(context.Background(), store.MediaItem{Kind: "series", Title: "测试剧", Year: 2016, TMDBID: 74747})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Scrape(context.Background(), Request{
			MediaItemID: itemID, TMDBID: 74747, Kind: "series", DirRel: dirRel, Season: 1, Episode: ep,
		}); err != nil {
			t.Fatalf("第 %d 集刮削失败: %v", ep, err)
		}
	}
	hits, misses := svc.FingerprintStats()
	// 3 集共 3 个分集 nfo + 5 个剧级文件（tvshow.nfo/poster/season01-poster/fanart/clearlogo）
	// ⇒ 首次读盘 6 次（5 剧级 + 1 分集），之后每集只多 1 次（分集 nfo）⇒ 合计 8 次。
	if misses != 6+2 {
		t.Errorf("3 集共应读盘 %d 次，实际 %d", 6+2, misses)
	}
	if hits != 5*2 {
		t.Errorf("剧级文件应命中 %d 次，实际 %d", 5*2, hits)
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
