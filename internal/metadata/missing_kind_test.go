package metadata

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"pandanexus/internal/store"
)

// missingKindOf 返回某条目当前缺失记录的类型（没有记录返回空串）。
func missingKindOf(t *testing.T, st *store.Store, itemID int64) string {
	t.Helper()
	rows, err := st.ListMetadataMissingByKind(context.Background(), "", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rows {
		if m.MediaItemID == itemID {
			return m.MissingKind
		}
	}
	return ""
}

// TestScrapeFailureKindsAreClassified 三类失败分别落对应 kind（BR-4.4）：
// 取数失败 = fetch_error，TMDB 未命中 = not_found，落盘失败 = write_error。
func TestScrapeFailureKindsAreClassified(t *testing.T) {
	ctx := context.Background()

	// 1) 取数失败（非网络类错误，如上游 500）→ fetch_error
	t.Run("取数失败", func(t *testing.T) {
		st, root, itemID := newScrapeEnv(t)
		fs := &FakeScraper{Cards: map[int64]Card{}, Err: errors.New("tmdb 返回 500")}
		svc := NewService(st, fs, Config{Root: root})
		res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 1, Kind: "movie", DirRel: "电影/取数失败"})
		if err != nil {
			t.Fatal(err)
		}
		if res.State != StateFailed {
			t.Errorf("state = %q, want failed", res.State)
		}
		if got := missingKindOf(t, st, itemID); got != store.MissingKindFetchError {
			t.Errorf("kind = %q, want %q", got, store.MissingKindFetchError)
		}
	})

	// 2) TMDB 未命中 → not_found（源真断供）
	t.Run("未命中", func(t *testing.T) {
		st, root, itemID := newScrapeEnv(t)
		fs := &FakeScraper{Cards: map[int64]Card{}}
		svc := NewService(st, fs, Config{Root: root})
		res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 999, Kind: "movie", DirRel: "电影/未命中"})
		if err != nil {
			t.Fatal(err)
		}
		if res.State != StateMissing {
			t.Errorf("state = %q, want missing", res.State)
		}
		if got := missingKindOf(t, st, itemID); got != store.MissingKindNotFound {
			t.Errorf("kind = %q, want %q", got, store.MissingKindNotFound)
		}
	})

	// 3) 落盘失败 → write_error（媒体根指向普通文件，MkdirAll 必然失败）
	t.Run("落盘失败", func(t *testing.T) {
		st, _, itemID := newScrapeEnv(t)
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
		svc := NewService(st, fs, Config{Root: blocker})
		res, err := svc.Scrape(ctx, Request{
			MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.State != StateFailed {
			t.Errorf("state = %q, want failed", res.State)
		}
		if got := missingKindOf(t, st, itemID); got != store.MissingKindWriteError {
			t.Errorf("kind = %q, want %q", got, store.MissingKindWriteError)
		}
	})
}

// TestScrapeSuccessClearsMissingRecord 落盘成功后清除该条目的缺失记录
// （BR-4.4：缺失标记只反映当前事实），且不残留旧类型。
func TestScrapeSuccessClearsMissingRecord(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	if err := st.InsertMetadataMissing(ctx, itemID, "fetch_error: timeout", store.MissingKindFetchError); err != nil {
		t.Fatal(err)
	}
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}}
	svc := NewService(st, fs, Config{Root: root})
	res, err := svc.Scrape(ctx, Request{
		MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone {
		t.Fatalf("state = %q, want done", res.State)
	}
	if n, _ := st.CountMetadataMissing(ctx); n != 0 {
		t.Errorf("落盘成功后应清除缺失记录，仍剩 %d 条", n)
	}
}

// TestScrapeNetworkSuspendWritesNoMissingRecord 出网不可达时挂起队列，
// 不写缺失记录（网络故障不是「源断供」，也不该被算成一条缺失）。
func TestScrapeNetworkSuspendWritesNoMissingRecord(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	fs := &FakeScraper{Cards: map[int64]Card{157336: testCard()}, Err: ErrNetwork}
	svc := NewService(st, fs, Config{Root: root})
	res, err := svc.Scrape(ctx, Request{
		MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/欧美/星际穿越 (2014)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateSuspendedNetwork {
		t.Fatalf("state = %q, want suspended_network", res.State)
	}
	if n, _ := st.CountMetadataMissing(ctx); n != 0 {
		t.Errorf("出网不可达不应写缺失记录，实际 %d 条", n)
	}
}
