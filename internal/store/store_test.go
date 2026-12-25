package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Migrate 需幂等
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("重复 Migrate 失败: %v", err)
	}
	return st, ctx
}

func TestMediaItemAndLink(t *testing.T) {
	st, ctx := newTestStore(t)

	id, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "movie", Title: "星际穿越", Year: 2014,
		P115FileID: "f-1001", P115Path: "/电影/科幻/星际穿越 (2014)/x.mkv",
		StrmRelPath: "电影/科幻/星际穿越 (2014)/星际穿越 (2014) - 1080p.strm",
		Category:    "科幻", State: "已整理",
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.GetMediaItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "已整理" || m.P115FileID != "f-1001" {
		t.Fatalf("条目读回不符: %+v", m)
	}

	// 首次写入
	changed, err := st.UpsertStrmLink(ctx, Link{
		MediaItemID: id, FileID: "f-1001", URL: "https://x.invalid/a?t=1",
		URLHash: "hash-1", CheckResult: "ok",
	})
	if err != nil || !changed {
		t.Fatalf("首次 upsert changed=%v err=%v", changed, err)
	}

	// 同 hash: 幂等
	changed, err = st.UpsertStrmLink(ctx, Link{
		MediaItemID: id, FileID: "f-1001", URL: "https://x.invalid/a?t=1",
		URLHash: "hash-1", CheckResult: "ok",
	})
	if err != nil || changed {
		t.Fatalf("同 hash 应不变化 changed=%v err=%v", changed, err)
	}

	// 新 hash: 更新 URL 并记 renewed_at
	changed, err = st.UpsertStrmLink(ctx, Link{
		MediaItemID: id, FileID: "f-1001", URL: "https://x.invalid/a?t=2",
		URLHash: "hash-2", CheckResult: "ok",
	})
	if err != nil || !changed {
		t.Fatalf("新 hash 应更新 changed=%v err=%v", changed, err)
	}
	l, err := st.GetStrmLink(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if l.URLHash != "hash-2" || l.URL != "https://x.invalid/a?t=2" || l.RenewedAt == "" {
		t.Fatalf("直链记录不符: %+v", l)
	}

	// 不存在的记录
	if _, err := st.GetStrmLink(ctx, 9999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("应返回 ErrNoRows, got %v", err)
	}
}

func TestUniqueIndexes(t *testing.T) {
	st, ctx := newTestStore(t)
	base := MediaItem{Kind: "movie", Title: "A", StrmRelPath: "电影/A.strm", P115FileID: "f1"}
	if _, err := st.InsertMediaItem(ctx, base); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaItem(ctx, base); err == nil {
		t.Fatal("相同 strm_rel_path 应违反唯一约束")
	}
}
