package transfer

import (
	"context"
	"testing"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func alertState(t *testing.T, st *store.Store, key string) store.AlertState {
	t.Helper()
	a, err := st.GetAlertState(context.Background(), key)
	if err != nil {
		t.Fatalf("GetAlertState(%s): %v", key, err)
	}
	return a
}

// BR-7.5：115 限流触发 warning 告警（不依赖通知通道），任务成功后恢复。
func TestRateLimitRaisesAndResolvesSilentAlert(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	mgr := health.NewManager(st, nil) // enabled=false：仍落 alert_state
	p := &fakeP115{saveErr: ClassifyError(429, "访问频繁，已触发风控", nil)}
	now := time.Now()
	svc := newTestService(st, cred, p, nil, nil, func(c *Config) {
		c.Alerter = mgr
		c.Now = func() time.Time { return now }
	})

	t1, _, _ := svc.Submit(ctx, "https://115.com/s/rl-alert", "/d", "")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	g1, _ := st.GetTransferTask(ctx, t1.ID)
	if g1.State != store.TransferRateLimited {
		t.Fatalf("应落 rate_limited: %s", g1.State)
	}
	a := alertState(t, st, health.AlertKeyRateLimit115)
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("限流告警应为 open/warning: %+v", a)
	}

	// 人工恢复 + 任务成功 → Resolve。
	if err := svc.UnblockAccount(ctx, "p115"); err != nil {
		t.Fatal(err)
	}
	p.saveErr = nil
	p.share = []ShareFile{{Path: "a.mkv", Size: 10}}
	p.entries = map[string][]ShareFile{"/d": {}}
	t2, _, _ := svc.Submit(ctx, "https://115.com/s/rl-ok", "/d", "")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	g2, _ := st.GetTransferTask(ctx, t2.ID)
	if g2.State != store.TransferDone {
		t.Fatalf("恢复后任务应完成: %s (%s)", g2.State, g2.FailureReason)
	}
	a = alertState(t, st, health.AlertKeyRateLimit115)
	if a.State != "resolved" {
		t.Fatalf("成功任务后限流告警应 resolved: %+v", a)
	}
}

// BR-7.5：冷却到期自动恢复 ok 时也解除限流告警。
func TestRateLimitAlertResolvedWhenCooldownExpires(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	mgr := health.NewManager(st, nil)
	p := &fakeP115{saveErr: ClassifyError(429, "频率过快", nil)}
	now := time.Now()
	svc := newTestService(st, cred, p, nil, nil, func(c *Config) {
		c.Alerter = mgr
		c.Now = func() time.Time { return now }
	})
	t1, _, _ := svc.Submit(ctx, "https://115.com/s/exp1", "/d", "")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_ = t1
	if a := alertState(t, st, health.AlertKeyRateLimit115); a.State != "open" {
		t.Fatalf("限流后应 open: %+v", a)
	}
	// 冷却到期后，accountBlocked 自动恢复 ok 分支 → Resolve。
	svc2 := newTestService(st, cred, p, nil, nil, func(c *Config) {
		c.Alerter = mgr
		c.Now = func() time.Time { return now.Add(2 * time.Minute) }
	})
	if blocked := svc2.accountBlocked(ctx, "share"); blocked {
		t.Fatalf("冷却到期后不应再阻塞")
	}
	if status, _ := cred.Status(ctx, "p115"); status != "ok" {
		t.Fatalf("冷却到期后凭据状态应恢复 ok, got %s", status)
	}
	if a := alertState(t, st, health.AlertKeyRateLimit115); a.State != "resolved" {
		t.Fatalf("冷却到期应 resolved: %+v", a)
	}
}

// BR-7.5：跨盘复制连续失败达到阈值触发 warning，成功一次清零并 Resolve。
func TestCrossPanFailureThresholdAlertRaiseAndResolve(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	mgr := health.NewManager(st, nil)
	svc := newTestService(st, nil, &fakeP115{}, nil, nil, func(c *Config) {
		c.Alerter = mgr
		c.CrossPanFailThreshold = 3
	})

	fail := func(id int64) {
		svc.trackCrossPanAlert(ctx, store.TransferTask{
			ID: id, Kind: "crosspan", State: store.TransferFailed, RawError: "download failed",
		})
	}
	fail(1)
	fail(2)
	if _, err := st.GetAlertState(ctx, health.AlertKeyCrossPanFailed); err == nil {
		t.Fatalf("未达阈值不应告警")
	}
	fail(3)
	a := alertState(t, st, health.AlertKeyCrossPanFailed)
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("达到阈值应 open/warning: %+v", a)
	}

	// 非 crosspan 任务不影响计数/告警。
	svc.trackCrossPanAlert(ctx, store.TransferTask{ID: 4, Kind: "share", State: store.TransferDone})
	if a := alertState(t, st, health.AlertKeyCrossPanFailed); a.State != "open" {
		t.Fatalf("share 任务不应解除跨盘告警: %+v", a)
	}

	// 跨盘成功 → 计数清零 + Resolve。
	svc.trackCrossPanAlert(ctx, store.TransferTask{ID: 5, Kind: "crosspan", State: store.TransferDone})
	a = alertState(t, st, health.AlertKeyCrossPanFailed)
	if a.State != "resolved" {
		t.Fatalf("成功后应 resolved: %+v", a)
	}
	if svc.crosspanFails != 0 {
		t.Fatalf("成功后计数应清零: %d", svc.crosspanFails)
	}
}

// 阈值可配置（2 次即触发）且 nil Alerter 安全。
func TestCrossPanThresholdConfigurableAndNilAlerterSafe(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	mgr := health.NewManager(st, nil)
	svc := newTestService(st, nil, &fakeP115{}, nil, nil, func(c *Config) {
		c.Alerter = mgr
		c.CrossPanFailThreshold = 2
	})
	svc.trackCrossPanAlert(ctx, store.TransferTask{ID: 1, Kind: "crosspan", State: store.TransferFailed})
	svc.trackCrossPanAlert(ctx, store.TransferTask{ID: 2, Kind: "crosspan", State: store.TransferFailed})
	if a := alertState(t, st, health.AlertKeyCrossPanFailed); a.State != "open" {
		t.Fatalf("阈值 2 应在第 2 次失败后 open: %+v", a)
	}

	// nil Alerter 不 panic。
	noAlert := newTestService(st, nil, &fakeP115{}, nil, nil, func(c *Config) {
		c.Alerter = nil
	})
	noAlert.trackCrossPanAlert(ctx, store.TransferTask{ID: 3, Kind: "crosspan", State: store.TransferFailed})
	noAlert.trackCrossPanAlert(ctx, store.TransferTask{ID: 4, Kind: "crosspan", State: store.TransferDone})
}

// 配置映射：config.Transfer.CrossPanFailThreshold → transfer.Config。
func TestFromConfigCrossPanFailThreshold(t *testing.T) {
	cfg := config.Default()
	cfg.Transfer.CrossPanFailThreshold = 5
	got := FromConfig(cfg.Transfer, cfg.Netdisk)
	if got.CrossPanFailThreshold != 5 {
		t.Fatalf("CrossPanFailThreshold = %d, want 5", got.CrossPanFailThreshold)
	}
}
