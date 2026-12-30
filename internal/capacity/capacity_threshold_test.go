package capacity

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func TestCheckDiskThreshold(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mgr := health.NewManager(st, nil)
	svc := &Service{
		st: st, alerter: mgr,
		cfg: Config{WarnPercent: 80, CriticalPercent: 90, Now: time.Now},
	}
	snap := func(pct int64, free int64) store.CapacitySnapshot {
		return store.CapacitySnapshot{Target: TargetDisk, Total: 100, Used: pct, Free: free, Signal: SignalOK}
	}
	state := func() store.AlertState {
		t.Helper()
		as, err := st.ListAlertStates(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range as {
			if a.DedupeKey == "capacity:host_disk" {
				return a
			}
		}
		return store.AlertState{}
	}

	// ≥80% → warning
	svc.checkDiskThreshold(ctx, snap(85, 15))
	a := state()
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("85%% alert=%+v", a)
	}
	// 低于阈值 → 恢复关闭
	svc.checkDiskThreshold(ctx, snap(50, 50))
	a = state()
	if a.State == "open" {
		t.Fatalf("50%% alert still open=%+v", a)
	}
	// ≥90% → critical（首次判定即 critical）
	svc.checkDiskThreshold(ctx, snap(95, 5))
	a = state()
	if a.State != "open" || a.Level != health.LevelCritical {
		t.Fatalf("95%% alert=%+v", a)
	}
	// 已 open 期间同键去重不重复升级/推送（保持既有告警去重语义）
	svc.checkDiskThreshold(ctx, snap(95, 5))
	if a2 := state(); a2.Level != health.LevelCritical || a2.State != "open" {
		t.Fatalf("dedupe alert=%+v", a2)
	}
}
