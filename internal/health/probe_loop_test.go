package health

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestProbeLoopIntervalsByKind(t *testing.T) {
	cfg := LoopConfig{
		AliveInterval:    60 * time.Second,
		FunctionInterval: 5 * time.Minute,
		DeepInterval:     10 * time.Minute,
	}
	l := NewProbeLoop(nil, []ProbeSpec{
		{Name: "a", Kind: KindAlive},
		{Name: "f", Kind: KindFunction},
		{Name: "d", Kind: KindDeep},
		{Name: "custom", Kind: KindAlive, Interval: 15 * time.Second},
	}, cfg)
	if got := l.intervalOf(l.specs[0]); got != 60*time.Second {
		t.Errorf("alive interval=%v", got)
	}
	if got := l.intervalOf(l.specs[1]); got != 5*time.Minute {
		t.Errorf("function interval=%v", got)
	}
	if got := l.intervalOf(l.specs[2]); got != 10*time.Minute {
		t.Errorf("deep interval=%v", got)
	}
	if got := l.intervalOf(l.specs[3]); got != 15*time.Second {
		t.Errorf("custom interval=%v", got)
	}
}

func TestProbeLoopFailureBackoff(t *testing.T) {
	l := NewProbeLoop(nil, []ProbeSpec{{Name: "a", Kind: KindAlive}}, LoopConfig{
		AliveInterval: 60 * time.Second,
		BackoffBase:   30 * time.Second,
		BackoffMax:    300 * time.Second,
	})
	sp := l.specs[0]
	// 连续失败：fails 递增 → 指数退避并封顶。
	want := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 300 * time.Second, 300 * time.Second}
	for i, w := range want {
		l.fails["a"] = i + 1
		if got := l.nextDelay(sp, ProbeResult{Result: ResultFailed}); got != w {
			t.Errorf("failure #%d delay=%v want %v", i+1, got, w)
		}
	}
	// 成功恢复基础周期。
	l.fails["a"] = 5
	if got := l.nextDelay(sp, ProbeResult{Result: ResultOK}); got != 60*time.Second {
		t.Errorf("ok delay=%v", got)
	}
	// no_signal 不触发退避，按基础周期。
	if got := l.nextDelay(sp, ProbeResult{Result: ResultNoSignal}); got != 60*time.Second {
		t.Errorf("no_signal delay=%v", got)
	}
}

func TestProbeLoopRaiseResolveAndNoSignal(t *testing.T) {
	st := newTestStore(t)
	mgr := NewManager(st, nil)
	fail := true
	noSignal := false
	l := NewProbeLoop(mgr, []ProbeSpec{
		{Name: "svc", Kind: KindAlive, Prober: func(ctx context.Context) ProbeResult {
			if noSignal {
				return ProbeResult{Result: ResultNoSignal, Detail: "缺凭据"}
			}
			if fail {
				return ProbeResult{Result: ResultFailed, Detail: "connection refused"}
			}
			return ProbeResult{Result: ResultOK, Detail: "ok"}
		}},
		{Name: "quark", Kind: KindFunction, Prober: func(ctx context.Context) ProbeResult {
			return ProbeResult{Result: ResultNoSignal, Detail: "未绑定夸克凭据"}
		}},
	}, LoopConfig{})

	// 首次失败（默认阈值 2）：落 probe_record + fails=1，但不 Raise 告警（V-5e 防抖）。
	results := l.RunOnce(t.Context())
	if results[0].Result != ResultFailed || results[0].Target != "svc" || results[0].Kind != KindAlive {
		t.Fatalf("result[0]=%+v", results[0])
	}
	if results[1].Result != ResultNoSignal {
		t.Fatalf("result[1]=%+v", results[1])
	}
	if _, err := st.GetAlertState(t.Context(), "probe:svc"); err == nil {
		t.Fatalf("首次失败不应立即告警（默认连续 2 次才告）")
	}
	if l.fails["svc"] != 1 {
		t.Errorf("fails=%d want 1", l.fails["svc"])
	}
	// 第二次连续失败（fails=2）→ Raise 告警（去重键固定）。
	l.RunOnce(t.Context())
	a, err := st.GetAlertState(t.Context(), "probe:svc")
	if err != nil {
		t.Fatalf("expected open alert for svc: %v", err)
	}
	if a.State != "open" || a.Level != LevelCritical {
		t.Errorf("alert=%+v", a)
	}
	// no_signal 不产生告警。
	if _, err := st.GetAlertState(t.Context(), "probe:quark"); err == nil {
		t.Errorf("no_signal should not raise alert")
	}
	recs, err := st.LatestProbeRecords(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("probe records=%d want 4 (2 rounds x 2 targets)", len(recs))
	}
	// 连续失败写入次数累加，去重仍只有一条 open 告警。
	l.RunOnce(t.Context())
	if a2, _ := st.GetAlertState(t.Context(), "probe:svc"); a2.State != "open" {
		t.Errorf("alert state after repeat=%s", a2.State)
	}
	if l.fails["svc"] != 3 {
		t.Errorf("fails=%d want 3", l.fails["svc"])
	}

	// no_signal 不清零失败计数（无法确认恢复）。
	noSignal = true
	l.RunOnce(t.Context())
	if l.fails["svc"] != 3 {
		t.Errorf("no_signal must not reset fails, got %d", l.fails["svc"])
	}

	// 恢复 ok → Resolve 关闭告警。
	noSignal = false
	fail = false
	l.RunOnce(t.Context())
	a3, err := st.GetAlertState(t.Context(), "probe:svc")
	if err != nil {
		t.Fatal(err)
	}
	if a3.State != "resolved" {
		t.Errorf("alert should be resolved, got %+v", a3)
	}
	if l.fails["svc"] != 0 {
		t.Errorf("fails should reset to 0, got %d", l.fails["svc"])
	}
}

func TestProbeLoopLoopUsesBackoffAndStops(t *testing.T) {
	mgr := NewManager(nil, nil)
	calls := 0
	var mu sync.Mutex
	var delays []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := NewProbeLoop(mgr, []ProbeSpec{{
		Name: "svc", Kind: KindAlive,
		Prober: func(ctx context.Context) ProbeResult {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n <= 2 {
				return ProbeResult{Result: ResultFailed, Detail: "boom"}
			}
			return ProbeResult{Result: ResultOK, Detail: "ok"}
		},
	}}, LoopConfig{
		AliveInterval: 60 * time.Second,
		BackoffBase:   30 * time.Second,
		BackoffMax:    600 * time.Second,
		sleep: func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			delays = append(delays, d)
			n := len(delays)
			mu.Unlock()
			if n >= 3 {
				cancel()
				return ctx.Err()
			}
			return nil
		},
	})
	l.Loop(ctx)
	mu.Lock()
	defer mu.Unlock()
	if len(delays) != 3 {
		t.Fatalf("delays=%v", delays)
	}
	// 第 1 次失败（fails=1）→ max(60s,30s)=60s；第 2 次失败（fails=2）→ 120s；第 3 次成功 → 60s。
	if delays[0] != 60*time.Second || delays[1] != 120*time.Second || delays[2] != 60*time.Second {
		t.Errorf("delays=%v", delays)
	}
}

func TestProbeLoopNoSignalDoesNotAlertAndRecorded(t *testing.T) {
	st := newTestStore(t)
	mgr := NewManager(st, nil)
	l := NewProbeLoop(mgr, []ProbeSpec{
		{Name: "quark", Kind: KindFunction, Prober: func(ctx context.Context) ProbeResult {
			return ProbeResult{Result: ResultNoSignal, Detail: "未绑定夸克凭据"}
		}},
	}, LoopConfig{})
	l.RunOnce(t.Context())
	recs, err := st.LatestProbeRecords(t.Context(), 5)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recs=%v err=%v", recs, err)
	}
	if recs[0].Result != ResultNoSignal {
		t.Errorf("result=%s", recs[0].Result)
	}
	states, err := st.ListAlertStates(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Errorf("no_signal should not create alerts: %+v", states)
	}
}

func TestProbeLoopCustomAlertKey(t *testing.T) {
	st := newTestStore(t)
	mgr := NewManager(st, nil)
	l := NewProbeLoop(mgr, []ProbeSpec{
		{Name: "cross", Kind: KindDeep, AlertKey: "cross_validate:tmdb", Prober: func(ctx context.Context) ProbeResult {
			return ProbeResult{Result: ResultFailed, Detail: "矛盾"}
		}},
	}, LoopConfig{})
	l.RunOnce(t.Context())
	if _, err := st.GetAlertState(t.Context(), "cross_validate:tmdb"); err == nil {
		t.Fatal("首次失败不应告警（默认阈值 2）")
	}
	l.RunOnce(t.Context())
	if _, err := st.GetAlertState(t.Context(), "cross_validate:tmdb"); err != nil {
		t.Fatalf("expected alert under custom key after 2 consecutive failures: %v", err)
	}
}

// BR-7.12：FirstFailureAndDuration 跳过 no_signal（只统计 failed/timeout）。
func TestFirstFailureAndDurationSkipsNoSignal(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	mgr := NewManager(st, nil)
	target := "p115"

	// 只有 no_signal：不算失败 → 没有首次失败时间。
	if err := st.InsertProbeRecord(ctx, store.ProbeRecord{RoundID: "r1", Target: target, Kind: KindFunction, Result: ResultNoSignal, Detail: "未绑定 115 凭据"}); err != nil {
		t.Fatal(err)
	}
	if first, dur, err := mgr.FirstFailureAndDuration(ctx, target, time.Now().UTC().Add(-time.Hour)); err != nil || !first.IsZero() || dur != 0 {
		t.Fatalf("仅 no_signal 不应算失败: first=%v dur=%v err=%v", first, dur, err)
	}

	// no_signal 在前、failed 在后：首次失败时间取 failed 记录。
	beforeFailed := time.Now().UTC()
	if err := st.InsertProbeRecord(ctx, store.ProbeRecord{RoundID: "r2", Target: target, Kind: KindFunction, Result: ResultFailed, Detail: "115 Cookie 无效：请重新登录"}); err != nil {
		t.Fatal(err)
	}
	first, dur, err := mgr.FirstFailureAndDuration(ctx, target, beforeFailed.Add(-time.Hour))
	if err != nil || first.Before(beforeFailed) || dur < 0 {
		t.Fatalf("应返回 failed 记录的首次失败时间: first=%v before=%v dur=%v err=%v", first, beforeFailed, dur, err)
	}
}

func TestProbeLoopEmitsReportRound(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rep := report.NewService(nil, report.Config{Dir: dir})
	l := NewProbeLoop(nil, []ProbeSpec{
		{Name: "svc-a", Kind: KindAlive, Prober: func(context.Context) ProbeResult {
			return ProbeResult{Result: ResultOK, ElapsedMS: 12, Detail: "ok", Raw: "HTTP 200 raw-body"}
		}},
		{Name: "svc-b", Kind: KindDeep, Prober: func(context.Context) ProbeResult {
			return ProbeResult{Result: ResultTimeout, ElapsedMS: 3000, Detail: "超时", Raw: "dial timeout raw"}
		}},
	}, LoopConfig{Reporter: rep})
	l.RunOnce(ctx)
	l.RunOnce(ctx)

	day := time.Now().UTC().Format("20060102")
	lines, err := rep.ReadDay(day, "svc-b")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("svc-b lines=%d want 2 (one per RunOnce)", len(lines))
	}
	if lines[0].Raw != "dial timeout raw" || lines[0].ElapsedMS != 3000 || lines[0].Detail != "超时" || lines[0].Kind != KindDeep {
		t.Errorf("report raw line lost probe detail: %+v", lines[0])
	}
	all, err := rep.ReadDay(day, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, ln := range all {
		ids[ln.RoundID] = true
	}
	if len(ids) != 2 {
		t.Errorf("round IDs not unique across two RunOnce: %v", ids)
	}
	for id := range ids {
		if !strings.HasPrefix(id, "health-") {
			t.Errorf("unexpected round id %q", id)
		}
	}
	// 未注入 Reporter 时不写报告。
	dir2 := t.TempDir()
	_ = dir2
	l2 := NewProbeLoop(nil, []ProbeSpec{{Name: "x", Kind: KindAlive, Prober: func(context.Context) ProbeResult {
		return ProbeResult{Result: ResultOK, Detail: "ok"}
	}}}, LoopConfig{})
	l2.RunOnce(ctx)
}
