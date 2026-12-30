package store

import (
	"testing"
	"time"
)

// TestProbeRecordRetentionCleanup 覆盖 BR-7 V-5b probe_record 保留期清理：
// 超期记录删除、保留期内记录保留、无超期记录时删除 0 条不报错。
func TestProbeRecordRetentionCleanup(t *testing.T) {
	st, ctx := newTestStore(t)
	now := time.Now().UTC()
	oldTarget := "verify_retention_old"
	newTarget := "verify_retention_new"

	// 旧记录（40 天前）与新记录（1 天前）
	if err := st.InsertProbeRecordAt(ctx, ProbeRecord{
		RoundID: "retention", Target: oldTarget, Kind: "liveness", Result: "ok", Detail: "old",
	}, now.AddDate(0, 0, -40)); err != nil {
		t.Fatalf("插入旧记录失败: %v", err)
	}
	if err := st.InsertProbeRecordAt(ctx, ProbeRecord{
		RoundID: "retention", Target: newTarget, Kind: "liveness", Result: "ok", Detail: "new",
	}, now.AddDate(0, 0, -1)); err != nil {
		t.Fatalf("插入新记录失败: %v", err)
	}

	// 30 天 cutoff：旧记录删除 1 条，新记录保留。
	n, err := st.DeleteProbeRecordsBefore(ctx, now.AddDate(0, 0, -30))
	if err != nil || n != 1 {
		t.Fatalf("清理 n=%d err=%v want 1", n, err)
	}
	recs, err := st.LatestProbeRecords(ctx, 100)
	if err != nil {
		t.Fatalf("读取 probe_record 失败: %v", err)
	}
	hasOld, hasNew := false, false
	for _, r := range recs {
		if r.Target == oldTarget {
			hasOld = true
		}
		if r.Target == newTarget {
			hasNew = true
		}
	}
	if hasOld {
		t.Fatal("40 天前旧记录应已删除")
	}
	if !hasNew {
		t.Fatal("保留期内新记录应保留")
	}

	// 已无超期记录时再清理：删除 0 条且不报错。
	n, err = st.DeleteProbeRecordsBefore(ctx, now.AddDate(0, 0, -30))
	if err != nil || n != 0 {
		t.Fatalf("重复清理 n=%d err=%v want 0", n, err)
	}
}
