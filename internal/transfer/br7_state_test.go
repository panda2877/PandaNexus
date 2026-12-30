package transfer

import (
	"context"
	"testing"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func crossPanTask(id int64, state string) store.TransferTask {
	return store.TransferTask{ID: id, Kind: "crosspan", State: state, RawError: "download failed"}
}

// BR-7.5：跨盘连续失败计数落 SQLite，重启（重建 Service）后延续且不重计。
func TestCrossPanFailsPersistAcrossRestart(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	mgr := health.NewManager(st, nil)
	newSvc := func() *Service {
		return newTestService(st, nil, &fakeP115{}, nil, nil, func(c *Config) {
			c.Alerter = mgr
			c.CrossPanFailThreshold = 3
		})
	}

	svc1 := newSvc()
	svc1.trackCrossPanAlert(ctx, crossPanTask(1, store.TransferFailed))
	svc1.trackCrossPanAlert(ctx, crossPanTask(2, store.TransferFailed))
	if n, err := st.LoadCrossPanFailures(ctx); err != nil || n != 2 {
		t.Fatalf("两次失败后持久化计数应为 2，got %d err=%v", n, err)
	}
	if _, err := st.GetAlertState(ctx, health.AlertKeyCrossPanFailed); err == nil {
		t.Fatalf("未达阈值不应告警")
	}

	// 模拟进程重启：新 Service 从 SQLite 读回计数 2（不重计为 0）。
	svc2 := newSvc()
	if svc2.crosspanFails != 2 {
		t.Fatalf("重启后应续接计数 2，got %d", svc2.crosspanFails)
	}
	if n, _ := st.LoadCrossPanFailures(ctx); n != 2 {
		t.Fatalf("重启加载不应改写/重计持久化计数，got %d", n)
	}

	// 重启后第 3 次失败即达阈值触发 warning（若重计为 0 则不会告警）。
	svc2.trackCrossPanAlert(ctx, crossPanTask(3, store.TransferFailed))
	a := alertState(t, st, health.AlertKeyCrossPanFailed)
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("重启后续接第 3 次失败应 open/warning: %+v", a)
	}
	if n, err := st.LoadCrossPanFailures(ctx); err != nil || n != 3 {
		t.Fatalf("达阈值后持久化计数应为 3，got %d err=%v", n, err)
	}

	// 跨盘复制成功一次 → 内存与持久化计数均清零 + Resolve。
	svc2.trackCrossPanAlert(ctx, crossPanTask(4, store.TransferDone))
	if svc2.crosspanFails != 0 {
		t.Fatalf("成功后内存计数应清零，got %d", svc2.crosspanFails)
	}
	if n, err := st.LoadCrossPanFailures(ctx); err != nil || n != 0 {
		t.Fatalf("成功后持久化计数应清零，got %d err=%v", n, err)
	}
	if a := alertState(t, st, health.AlertKeyCrossPanFailed); a.State != "resolved" {
		t.Fatalf("成功后告警应 resolved: %+v", a)
	}

	// 清零结果在重启后延续。
	svc3 := newSvc()
	if svc3.crosspanFails != 0 {
		t.Fatalf("清零后重启计数应仍为 0，got %d", svc3.crosspanFails)
	}
}
