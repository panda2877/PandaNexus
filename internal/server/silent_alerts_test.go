package server

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"pandanexus/internal/health"
	"pandanexus/internal/organize"
	"pandanexus/internal/store"
)

func newSilentAlertTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &Server{st: st, alerts: health.NewManager(st, nil)}, st
}

// BR-7.5：115 风控回调 p115OnRateLimit → 经共享 health.Manager 落 warning 告警（通知通道未启用也落库）。
func TestP115OnRateLimitRaisesSilentAlert(t *testing.T) {
	ctx := context.Background()
	srv, st := newSilentAlertTestServer(t)
	srv.p115OnRateLimit(ctx, errors.New("触发风控 429"))

	a, err := st.GetAlertState(ctx, health.AlertKeyRateLimit115)
	if err != nil {
		t.Fatalf("GetAlertState: %v", err)
	}
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("限流告警应为 open/warning: %+v", a)
	}
	if lvl, _, err := st.GetAccountCooldown(ctx, "p115"); err != nil || lvl != 1 {
		t.Fatalf("冷却档位应升到 1: lvl=%d err=%v", lvl, err)
	}
}

// s.alerts 为 nil 时 alertSink 安全（不 panic，返回 false）。
func TestAlertSinkNilSafe(t *testing.T) {
	srv := &Server{}
	raised, err := srv.alertSink().Raise(context.Background(), health.Alert{
		Level: health.LevelWarning, Key: health.AlertKeyRateLimit115, Title: "x",
	})
	if err != nil || raised {
		t.Fatalf("nil alerts 应安全返回 false,nil: raised=%v err=%v", raised, err)
	}
	resolved, err := srv.alertSink().Resolve(context.Background(), health.AlertKeyRateLimit115, "x", "y")
	if err != nil || resolved {
		t.Fatalf("nil alerts Resolve 应安全返回 false,nil: resolved=%v err=%v", resolved, err)
	}
	srv.raiseSilentAlert(context.Background(), health.AlertKeyRateLimit115, "x", "y")
}

// emptyInboxLister 返回空待整理目录（离线模拟「115 可正常列举」）。
type emptyInboxLister struct{}

func (emptyInboxLister) List(context.Context, string) ([]organize.InboxEntry, error) { return nil, nil }

// BR-7.5 / BR-07 #4：netdisk:115_rate_limited 告警 Raise→Resolve 闭环（限流触发 → 恢复解除 → 再次触发重开）。
func TestP115RateLimitAlertRaiseResolveClosure(t *testing.T) {
	ctx := context.Background()
	srv, st := newSilentAlertTestServer(t)

	// 限流触发：p115OnRateLimit 升级冷却 + 落 open/warning 告警。
	srv.p115OnRateLimit(ctx, errors.New("访问频繁，已触发风控"))
	a, err := st.GetAlertState(ctx, health.AlertKeyRateLimit115)
	if err != nil || a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("限流触发应 open/warning: %+v err=%v", a, err)
	}
	if lvl, _, err := st.GetAccountCooldown(ctx, "p115"); err != nil || lvl != 1 {
		t.Fatalf("冷却档位应升到 1: lvl=%d err=%v", lvl, err)
	}

	// 恢复解除：整理扫描可正常列举待整理目录（service_ext.go Scan 内置 Resolve）。
	svc := organize.NewService(st, nil, nil, organize.Config{
		Root: t.TempDir(), InboxDir: "待整理", Rules: organize.DefaultRules(), Alerter: srv.alerts,
	})
	svc.SetLister(emptyInboxLister{})
	if _, err := svc.Scan(ctx); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	a, err = st.GetAlertState(ctx, health.AlertKeyRateLimit115)
	if err != nil || a.State != "resolved" {
		t.Fatalf("恢复列举后应 resolved: %+v err=%v", a, err)
	}

	// 再次限流 → 重新 open（冷却继续升档）。
	srv.p115OnRateLimit(ctx, errors.New("触发风控 429"))
	a, err = st.GetAlertState(ctx, health.AlertKeyRateLimit115)
	if err != nil || a.State != "open" {
		t.Fatalf("再次限流应重新 open: %+v err=%v", a, err)
	}
	if lvl, _, err := st.GetAccountCooldown(ctx, "p115"); err != nil || lvl != 2 {
		t.Fatalf("冷却档位应升到 2: lvl=%d err=%v", lvl, err)
	}
}
