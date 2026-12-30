package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// BR-7.5：跨盘失败计数与待整理首见时间写入 SQLite，重新打开 store（重启）后读回。
func TestBR7StatePersistAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "br7.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := st.SaveCrossPanFailures(ctx, 2); err != nil {
		t.Fatalf("SaveCrossPanFailures: %v", err)
	}
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	p1 := "待整理/某片.2020.1080p.mkv"
	p2 := "待整理/别片.2021.1080p.mkv"
	if err := st.SetInboxFirstSeen(ctx, p1, t0); err != nil {
		t.Fatalf("SetInboxFirstSeen p1: %v", err)
	}
	if err := st.SetInboxFirstSeen(ctx, p2, t0.Add(time.Hour)); err != nil {
		t.Fatalf("SetInboxFirstSeen p2: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// 重新打开（模拟进程重启）。
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	n, err := st2.LoadCrossPanFailures(ctx)
	if err != nil || n != 2 {
		t.Fatalf("重启后计数应读回 2，got %d err=%v", n, err)
	}
	got, err := st2.ListInboxFirstSeen(ctx)
	if err != nil {
		t.Fatalf("ListInboxFirstSeen: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("重启后应有 2 条首见时间，got %d: %+v", len(got), got)
	}
	if !got[p1].Equal(t0) {
		t.Fatalf("重启后 p1 首见时间应延续 %s，got %s", t0, got[p1])
	}
	if !got[p2].Equal(t0.Add(time.Hour)) {
		t.Fatalf("重启后 p2 首见时间应延续 %s，got %s", t0.Add(time.Hour), got[p2])
	}
}

// BR-7.5：跨盘成功清零（删除计数行）；条目消失清理（删除首见行），重开库后保持清零/清理结果。
func TestBR7StateResetAndCleanup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "br7.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := st.SaveCrossPanFailures(ctx, 3); err != nil {
		t.Fatalf("SaveCrossPanFailures: %v", err)
	}
	p := "待整理/某片.2020.1080p.mkv"
	if err := st.SetInboxFirstSeen(ctx, p, time.Now()); err != nil {
		t.Fatalf("SetInboxFirstSeen: %v", err)
	}
	// 重复写入同一路径（upsert）不产生多行。
	if err := st.SetInboxFirstSeen(ctx, p, time.Now()); err != nil {
		t.Fatalf("SetInboxFirstSeen upsert: %v", err)
	}
	if err := st.ResetCrossPanFailures(ctx); err != nil {
		t.Fatalf("ResetCrossPanFailures: %v", err)
	}
	if err := st.DeleteInboxFirstSeen(ctx, p); err != nil {
		t.Fatalf("DeleteInboxFirstSeen: %v", err)
	}
	if err := st.SaveCrossPanFailures(ctx, 1); err != nil {
		t.Fatalf("SaveCrossPanFailures after reset: %v", err)
	}
	if err := st.ResetCrossPanFailures(ctx); err != nil {
		t.Fatalf("ResetCrossPanFailures 2: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	n, err := st2.LoadCrossPanFailures(ctx)
	if err != nil || n != 0 {
		t.Fatalf("清零后重开应读回 0，got %d err=%v", n, err)
	}
	got, err := st2.ListInboxFirstSeen(ctx)
	if err != nil {
		t.Fatalf("ListInboxFirstSeen: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("清理后重开应无首见行，got %+v", got)
	}
}
