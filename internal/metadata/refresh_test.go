package metadata

import (
	"context"
	"errors"
	"testing"
)

// TestScrapeTriggersEmbyRefresh 成功落盘后要通知 Emby 刷新库（BR-4.2）；
// 失败（未命中）时不应触发。
func TestScrapeTriggersEmbyRefresh(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{
		157336: {TMDBID: 157336, Kind: "movie", Title: "星际穿越", Year: 2014},
	}}
	refreshed := 0
	svc := NewService(st, fs, Config{Root: root})
	svc.SetRefreshEmby(func(context.Context) error {
		refreshed++
		return nil
	})

	if _, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/刷新测试"}); err != nil {
		t.Fatal(err)
	}
	if refreshed != 1 {
		t.Errorf("成功落盘后应触发一次 Emby 刷新，实际 %d 次", refreshed)
	}

	// 未命中 → 不应触发刷新
	before := refreshed
	if _, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 999999, Kind: "movie", DirRel: "电影/未命中"}); err != nil {
		t.Fatal(err)
	}
	if refreshed != before {
		t.Errorf("未命中不应触发 Emby 刷新：%d → %d", before, refreshed)
	}
}

// TestScrapeRefreshErrorDoesNotFailScrape 刷新失败不能影响已落盘的结果（只记日志）。
func TestScrapeRefreshErrorDoesNotFailScrape(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{
		157336: {TMDBID: 157336, Kind: "movie", Title: "星际穿越", Year: 2014},
	}}
	svc := NewService(st, fs, Config{Root: root})
	svc.SetRefreshEmby(func(context.Context) error { return errors.New("emby 刷新失败") })
	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/刷新失败"})
	if err != nil {
		t.Fatalf("刷新失败不应让刮削失败: %v", err)
	}
	if res.State != StateDone {
		t.Errorf("刮削状态 = %s, want done", res.State)
	}
}
