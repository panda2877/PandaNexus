package server

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"pandanexus/internal/health"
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
