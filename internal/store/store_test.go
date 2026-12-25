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

func TestUpdateMediaItemStateAndFailure(t *testing.T) {
	st, ctx := newTestStore(t)
	id, err := st.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "状态机", StrmRelPath: "电影/状态机.strm", State: "待识别"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateMediaItemState(ctx, id, "已识别", ""); err != nil {
		t.Fatal(err)
	}
	m, err := st.GetMediaItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "已识别" || m.FailureKind != "" {
		t.Fatalf("状态未落库: %+v", m)
	}
	if err := st.UpdateMediaItemState(ctx, id, "降级", "link_invalid"); err != nil {
		t.Fatal(err)
	}
	m, _ = st.GetMediaItem(ctx, id)
	if m.State != "降级" || m.FailureKind != "link_invalid" {
		t.Fatalf("失败种类未落库: %+v", m)
	}
	if err := st.UpdateMediaItemState(ctx, 9999, "已识别", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在的条目应返回 ErrNoRows, got %v", err)
	}
}

func TestStrmLinkIdempotentAndRenewedAt(t *testing.T) {
	st, ctx := newTestStore(t)
	id, err := st.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "直链", StrmRelPath: "电影/直链.strm"})
	if err != nil {
		t.Fatal(err)
	}
	base := Link{MediaItemID: id, FileID: "f1", URL: "https://x.invalid/1", URLHash: "h1", CheckResult: "ok"}
	changed, err := st.UpsertStrmLink(ctx, base)
	if err != nil || !changed {
		t.Fatalf("首次写入应 changed=true: changed=%v err=%v", changed, err)
	}
	l, err := st.GetStrmLink(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if l.RenewedAt != "" || l.URLHash != "h1" {
		t.Fatalf("首次写入不应有 renewed_at: %+v", l)
	}
	// 同 hash：幂等，不改 renewed_at
	changed, err = st.UpsertStrmLink(ctx, base)
	if err != nil || changed {
		t.Fatalf("同 hash 应 changed=false: changed=%v err=%v", changed, err)
	}
	// 不同 hash：更新并记 renewed_at
	changed, err = st.UpsertStrmLink(ctx, Link{MediaItemID: id, FileID: "f1", URL: "https://x.invalid/2", URLHash: "h2", CheckResult: "ok"})
	if err != nil || !changed {
		t.Fatalf("换链应 changed=true: changed=%v err=%v", changed, err)
	}
	l, _ = st.GetStrmLink(ctx, id)
	if l.URLHash != "h2" || l.RenewedAt == "" {
		t.Fatalf("换链应更新 hash 并记 renewed_at: %+v", l)
	}
	// 记录失败种类不改 url_hash
	if err := st.UpdateStrmLinkCheck(ctx, id, "link_invalid", "link_invalid", "http 403"); err != nil {
		t.Fatal(err)
	}
	l, _ = st.GetStrmLink(ctx, id)
	if l.URLHash != "h2" || l.CheckResult != "link_invalid" || l.FailureKind != "link_invalid" || l.RawError != "http 403" {
		t.Fatalf("失败记录不符: %+v", l)
	}
}

func TestLibraryIndexTaskIdemUpsert(t *testing.T) {
	st, ctx := newTestStore(t)
	id, err := st.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "任务", StrmRelPath: "电影/任务.strm"})
	if err != nil {
		t.Fatal(err)
	}
	key := IndexTaskIdemKey(id, 42)
	if key != "1:42" {
		t.Fatalf("幂等键格式=%q want=%q", key, "1:42")
	}
	first, created, err := st.UpsertLibraryIndexTask(ctx, LibraryIndexTask{
		MediaItemID: id, OrganizeTaskID: 42, IdemKey: key, State: "running",
	})
	if err != nil || !created {
		t.Fatalf("首次写入应 created=true: %v %v", created, err)
	}
	second, created, err := st.UpsertLibraryIndexTask(ctx, LibraryIndexTask{
		MediaItemID: id, OrganizeTaskID: 42, IdemKey: key, State: "done",
	})
	if err != nil || created || second != first {
		t.Fatalf("重复写入应更新同一行: id=%d(首次 %d) created=%v err=%v", second, first, created, err)
	}
	n, err := st.CountLibraryIndexTasks(ctx)
	if err != nil || n != 1 {
		t.Fatalf("重复触发不应新增行: n=%d err=%v", n, err)
	}
	task, err := st.GetLibraryIndexTaskByIdem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != "done" || task.ID != first {
		t.Fatalf("任务应更新为 done: %+v", task)
	}
	// 不同组织任务 id → 不同幂等键 → 新行
	key2 := IndexTaskIdemKey(id, 43)
	if _, created, err := st.UpsertLibraryIndexTask(ctx, LibraryIndexTask{
		MediaItemID: id, OrganizeTaskID: 43, IdemKey: key2, State: "pending",
	}); err != nil || !created {
		t.Fatalf("新幂等键应新增行: created=%v err=%v", created, err)
	}
	if n, _ := st.CountLibraryIndexTasks(ctx); n != 2 {
		t.Fatalf("行数=%d want=2", n)
	}
}
