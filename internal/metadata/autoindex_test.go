package metadata

import (
	"context"
	"errors"
	"testing"
)

// 刮削落定（done / missing）→ 触发入库钩子（W-13）。
// 钩子必须落在刮削任务落库之后：Emby 扫库时要同时看到 nfo/图片与新写的 .strm。
func TestAutoIndexHookFiresOnDoneAndMissing(t *testing.T) {
	ctx := context.Background()

	// done：刮到内容
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
	svc := NewService(st, fs, Config{Root: root})
	var called []int64
	svc.SetOnScraped(func(ctx context.Context, id int64) error {
		called = append(called, id)
		task, err := st.GetLatestMetadataTaskByItem(ctx, id)
		if err != nil {
			t.Errorf("钩子里读不到刮削任务: %v", err)
			return nil
		}
		if task.State != StateDone {
			t.Errorf("钩子触发时刮削任务状态 = %q，期望 done", task.State)
		}
		return nil
	})
	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/落定"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone {
		t.Fatalf("state = %q, want done", res.State)
	}
	if len(called) != 1 || called[0] != itemID {
		t.Fatalf("刮削落定应触发一次入库钩子: %v", called)
	}

	// missing：TMDB 未命中也算「已刮削」，同样触发入库
	st2, root2, itemID2 := newScrapeEnv(t)
	fs2 := &FakeScraper{Cards: map[int64]Card{}}
	svc2 := NewService(st2, fs2, Config{Root: root2})
	called2 := 0
	svc2.SetOnScraped(func(ctx context.Context, id int64) error {
		called2++
		task, err := st2.GetLatestMetadataTaskByItem(ctx, id)
		if err != nil {
			t.Errorf("钩子里读不到刮削任务: %v", err)
			return nil
		}
		if task.State != StateMissing {
			t.Errorf("钩子触发时刮削任务状态 = %q，期望 missing", task.State)
		}
		return nil
	})
	res2, err := svc2.Scrape(ctx, Request{MediaItemID: itemID2, TMDBID: 999, Kind: "movie", DirRel: "电影/未命中"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != StateMissing {
		t.Fatalf("state = %q, want missing", res2.State)
	}
	if called2 != 1 {
		t.Fatalf("未命中也应触发入库钩子，实际 %d 次", called2)
	}
}

// failed / suspended_network → 不触发入库钩子：
// 断供时不入库，条目保持「已刮削」等待重试（W-13）。
func TestAutoIndexHookSilentOnFailedAndSuspended(t *testing.T) {
	ctx := context.Background()

	// failed：抓取报错
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Err: errors.New("tmdb 炸了")}
	svc := NewService(st, fs, Config{Root: root})
	called := 0
	svc.SetOnScraped(func(ctx context.Context, id int64) error {
		called++
		return nil
	})
	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/失败"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateFailed {
		t.Fatalf("state = %q, want failed", res.State)
	}
	if called != 0 {
		t.Errorf("failed 不应触发入库钩子，实际 %d 次", called)
	}
	mi, _ := st.GetMediaItem(ctx, itemID)
	if mi.State != "已刮削" {
		t.Errorf("failed 后条目应保持「已刮削」，实际 %q", mi.State)
	}

	// suspended_network：出网不可达
	st2, root2, itemID2 := newScrapeEnv(t)
	fs2 := &FakeScraper{Err: ErrNetwork}
	svc2 := NewService(st2, fs2, Config{Root: root2})
	called2 := 0
	svc2.SetOnScraped(func(ctx context.Context, id int64) error {
		called2++
		return nil
	})
	res2, err := svc2.Scrape(ctx, Request{MediaItemID: itemID2, TMDBID: 157336, Kind: "movie", DirRel: "电影/挂起"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != StateSuspendedNetwork {
		t.Fatalf("state = %q, want suspended_network", res2.State)
	}
	if called2 != 0 {
		t.Errorf("挂起不应触发入库钩子，实际 %d 次", called2)
	}
}

// 入库钩子报错不能影响刮削链：刮削结论与条目状态照旧落库（W-13）。
func TestAutoIndexHookErrorDoesNotBreakScrape(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
	svc := NewService(st, fs, Config{Root: root})
	svc.SetOnScraped(func(ctx context.Context, id int64) error {
		return errors.New("入库失败")
	})

	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/钩子报错"})
	if err != nil {
		t.Fatalf("钩子报错不应让刮削失败: %v", err)
	}
	if res.State != StateDone {
		t.Errorf("刮削状态 = %q, want done", res.State)
	}
	task, err := st.GetLatestMetadataTaskByItem(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != StateDone {
		t.Errorf("刮削任务状态 = %q, want done", task.State)
	}
	mi, _ := st.GetMediaItem(ctx, itemID)
	if mi.State != "已刮削" {
		t.Errorf("条目状态 = %q, want 已刮削", mi.State)
	}
}
