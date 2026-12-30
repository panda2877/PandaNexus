package guard

import (
	"context"
	"path/filepath"
	"testing"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// flakyInsp 的 INV-3 探测按脚本依次返回结果。
type flakyInsp struct {
	probeResults []bool // true=可达
	idx          int
}

func (f *flakyInsp) ScrapeSignals(context.Context) ([]Signal, error) {
	return []Signal{{API: "emby", FieldPath: "X", Value: "ok"}}, nil
}
func (f *flakyInsp) TranscodeSignals(context.Context) ([]Signal, error) {
	return []Signal{{API: "emby", FieldPath: "Y", Value: "ok"}}, nil
}
func (f *flakyInsp) ServerID(_ context.Context, base string) (Signal, error) {
	return Signal{API: base, FieldPath: "Id", Value: "sid"}, nil
}
func (f *flakyInsp) ProxyReachable(context.Context) (Signal, error) {
	ok := true
	if f.idx < len(f.probeResults) {
		ok = f.probeResults[f.idx]
	}
	f.idx++
	if ok {
		return Signal{API: "proxy", FieldPath: "tmdb_reachable", Value: "reachable"}, nil
	}
	return Signal{API: "proxy", FieldPath: "tmdb_reachable", Value: "unreachable", Violated: true}, nil
}

// TestProxyFlakeNeedsConsecutiveFailures 回归：经代理探测单次失败只算抖动（无信号源），
// 连续两次失败才判破坏并开 critical 告警——避免告警一开一关地抖。
func TestProxyFlakeNeedsConsecutiveFailures(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mgr := health.NewManager(st, []health.Notifier{health.NewFakeNotifier("flaky")})
	insp := &flakyInsp{probeResults: []bool{true, false, false}}
	svc := NewService(st, insp, mgr, "http://entry", "http://emby")

	rep1, _ := svc.Check(ctx)
	if rep1.Verdicts[INV3] != VerdictOK {
		t.Fatalf("首次可达应判 ok，得到 %s", rep1.Verdicts[INV3])
	}
	rep2, _ := svc.Check(ctx)
	if rep2.Verdicts[INV3] != VerdictNoSignal {
		t.Errorf("单次失败应记无信号源，得到 %s", rep2.Verdicts[INV3])
	}
	if len(rep2.NewAlert) != 0 {
		t.Errorf("单次失败不应开告警：%v", rep2.NewAlert)
	}
	rep3, _ := svc.Check(ctx)
	if rep3.Verdicts[INV3] != VerdictViolated {
		t.Errorf("连续两次失败应判破坏，得到 %s", rep3.Verdicts[INV3])
	}
	if len(rep3.NewAlert) != 1 {
		t.Errorf("连续失败应开一条 critical 告警：%v", rep3.NewAlert)
	}
}
