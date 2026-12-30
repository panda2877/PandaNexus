package organize

import (
	"context"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

type staticLister struct{ entries []InboxEntry }

func (l *staticLister) List(_ context.Context, _ string) ([]InboxEntry, error) {
	return l.entries, nil
}

func getAlert(t *testing.T, st *store.Store, key string) (store.AlertState, bool) {
	t.Helper()
	a, err := st.GetAlertState(context.Background(), key)
	if err != nil {
		return store.AlertState{}, false
	}
	return a, true
}

// BR-7.5：待整理条目滞留超过阈值触发 warning，清空后 Resolve。
func TestInboxStuckAlertRaiseAndResolve(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	mgr := health.NewManager(st, nil) // enabled=false 仍落 alert_state
	now := time.Now()
	entries := []InboxEntry{{Path: "待整理/某片.2020.1080p.mkv", Name: "某片.2020.1080p.mkv"}}
	lister := &staticLister{entries: entries}
	svc := NewService(st, &fakeSearcher{}, nil, Config{
		Root: root, InboxDir: "待整理", Rules: DefaultRules(),
		StuckThreshold: time.Hour,
		Alerter:        mgr,
		Now:            func() time.Time { return now },
	})
	svc.SetLister(lister)

	// 首次扫描：条目刚出现，未超阈值 → 不告警。
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := getAlert(t, st, health.AlertKeyOrganizeStuck); ok {
		t.Fatalf("首次扫描不应告警")
	}

	// 30 分钟后仍未超阈值。
	now = now.Add(30 * time.Minute)
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := getAlert(t, st, health.AlertKeyOrganizeStuck); ok {
		t.Fatalf("未超阈值不应告警")
	}

	// 超过 1 小时 → open/warning。
	now = now.Add(31 * time.Minute)
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	a, ok := getAlert(t, st, health.AlertKeyOrganizeStuck)
	if !ok || a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("滞留超阈值应 open/warning: %+v", a)
	}

	// 待整理目录清空 → resolved。
	lister.entries = nil
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	a, ok = getAlert(t, st, health.AlertKeyOrganizeStuck)
	if !ok || a.State != "resolved" {
		t.Fatalf("清空后应 resolved: %+v", a)
	}
}

// BR-7.5：整理扫描可正常列举待整理目录 → 解除 115 限流告警。
func TestScanResolves115RateLimitAlert(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	mgr := health.NewManager(st, nil)
	if _, err := mgr.Raise(ctx, health.Alert{
		Level: health.LevelWarning, Key: health.AlertKeyRateLimit115,
		Title: "115 触发风控限流", Detail: "test",
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, &fakeSearcher{}, nil, Config{
		Root: root, InboxDir: "待整理", Rules: DefaultRules(), Alerter: mgr,
	})
	svc.SetLister(&staticLister{})
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	a, ok := getAlert(t, st, health.AlertKeyRateLimit115)
	if !ok || a.State != "resolved" {
		t.Fatalf("可正常列举后应 resolved: %+v", a)
	}
}

// nil Alerter 安全（不 panic）且默认滞留阈值 1 小时。
func TestInboxStuckNilAlerterSafe(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	now := time.Now()
	lister := &staticLister{entries: []InboxEntry{{Path: "待整理/某片.2020.1080p.mkv", Name: "某片.2020.1080p.mkv"}}}
	svc := NewService(st, &fakeSearcher{}, nil, Config{
		Root: root, InboxDir: "待整理", Rules: DefaultRules(),
		Alerter: nil,
		Now:     func() time.Time { return now },
	})
	if svc.cfg.StuckThreshold != time.Hour {
		t.Fatalf("默认滞留阈值应为 1h: %v", svc.cfg.StuckThreshold)
	}
	svc.SetLister(lister)
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
}
