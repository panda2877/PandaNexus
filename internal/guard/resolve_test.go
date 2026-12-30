package guard

import (
	"context"
	"path/filepath"
	"testing"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// stubInsp 是可控的 Inspector（只关心 INV-1 的判定）。
type stubInsp struct{ scrapeViolated bool }

func (s stubInsp) ScrapeSignals(context.Context) ([]Signal, error) {
	return []Signal{{API: "emby", FieldPath: "LibraryOptions.EnableRealtimeMonitor", Value: "true", Violated: s.scrapeViolated}}, nil
}
func (s stubInsp) TranscodeSignals(context.Context) ([]Signal, error) {
	return []Signal{{API: "emby", FieldPath: "Policy.EnableVideoPlaybackTranscoding", Value: "false"}}, nil
}
func (s stubInsp) ServerID(_ context.Context, base string) (Signal, error) {
	return Signal{API: base, FieldPath: "Id", Value: "sid-1"}, nil
}
func (s stubInsp) ProxyReachable(context.Context) (Signal, error) {
	return Signal{API: "proxy", FieldPath: "tmdb_reachable", Value: "reachable"}, nil
}

// TestGuardResolvesOpenAlertWhenVerdictOK 回归：告警处于 open、但 invariant_state
// 已被别处写成 ok 时，本轮判定为 ok 仍必须把告警关掉——
// 否则状态被外部改写一次，告警就会永远挂着（2026-12-30 真机发现）。
func TestGuardResolvesOpenAlertWhenVerdictOK(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mgr := health.NewManager(st, []health.Notifier{health.NewFakeNotifier("resolve-test")})

	// 1) 先破坏一轮 → 告警 open
	bad := NewService(st, stubInsp{scrapeViolated: true}, mgr, "http://entry", "http://emby")
	rep, _ := bad.Check(ctx)
	if rep.Verdicts[INV1] != VerdictViolated {
		t.Fatalf("INV1 应判破坏，得到 %s", rep.Verdicts[INV1])
	}
	al, err := st.GetAlertState(ctx, "invariant:"+INV1)
	if err != nil || al.State != "open" {
		t.Fatalf("告警应为 open：%+v err=%v", al, err)
	}

	// 2) 模拟「状态被别处改写成 ok」（CLI 校验就会这么干）但告警仍是 open
	if err := st.UpsertInvariantState(ctx, INV1, VerdictOK, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}

	// 3) 再校验一轮（判定 ok）→ 告警必须被关掉
	good := NewService(st, stubInsp{scrapeViolated: false}, mgr, "http://entry", "http://emby")
	rep2, _ := good.Check(ctx)
	if rep2.Verdicts[INV1] != VerdictOK {
		t.Fatalf("INV1 应判 ok，得到 %s", rep2.Verdicts[INV1])
	}
	al2, err := st.GetAlertState(ctx, "invariant:"+INV1)
	if err != nil {
		t.Fatal(err)
	}
	if al2.State != "resolved" {
		t.Errorf("告警应为 resolved，实际 %q（resolved_at=%q）", al2.State, al2.ResolvedAt)
	}
}
