package patrol

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/probe"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

const testFileID = "f-2001"

type patrolEnv struct {
	st   *store.Store
	svc  *library.Service
	rep  *report.Service
	fake *linkprovider.FakeProvider
	now  time.Time
	item int64
	root string
}

func newPatrolEnv(t *testing.T, expireAfter time.Duration) *patrolEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "patrol.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	env := &patrolEnv{
		st: st, now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		root: t.TempDir(),
	}
	env.fake = linkprovider.NewFake(linkprovider.FakeScript{
		URL:      "https://cdn.example.invalid/p115/v1?t=1",
		ExpireAt: env.now.Add(expireAfter),
	})
	rel, err := strm.MovieRelPath("科幻", "巡检测试", 2025, 0, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(st, env.fake, library.Config{
		Root: env.root,
		Now:  func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	env.svc = svc
	id, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "巡检测试", Year: 2025,
		P115FileID: testFileID, P115Path: "/电影/科幻/x.mkv",
		StrmRelPath: rel, Category: "科幻", State: library.StateScraped,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.item = id
	// 入库写直链（ModeDirect，带 expires_at）
	if _, err := svc.Index(ctx, id, 0); err != nil {
		t.Fatalf("Index: %v", err)
	}
	env.rep = report.NewService(st, report.Config{Dir: t.TempDir()})
	return env
}

func fastLimiter() *ratelimit.Limiter {
	return ratelimit.New(ratelimit.Config{MinGap: 0, BackoffBase: time.Nanosecond, BackoffMax: time.Nanosecond})
}

func playableProbe(_ context.Context, _, _ string) probe.LinkResult {
	return probe.LinkResult{
		Status: 206, ContentType: "video/x-matroska", ContentRange: "bytes 0-1023/5000",
		RequestedRange: "bytes=0-1023", ContentLength: 5000, ElapsedMS: 5,
	}
}

// 一轮巡检：到期的 direct 链路续期 + 抽检样本 → 落 probe_record / strm_link / 报告轮次。
func TestPatrol_RunOnce_renewAndProbe(t *testing.T) {
	env := newPatrolEnv(t, 15*time.Minute)
	// 推到到期前 5 分钟（< RenewSkew 10m）→ RenewDue
	env.now = env.now.Add(10 * time.Minute)

	pt := New(env.st, env.svc, env.rep, Config{
		Sample:  1,
		Limiter: fastLimiter(),
		probeFn: playableProbe,
		Now:     func() time.Time { return env.now },
	})
	round, err := pt.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !round.OK {
		t.Fatalf("round.OK = false, items=%+v", round.Items)
	}
	if len(round.Items) != 2 {
		t.Fatalf("本轮条目 = %d，期望 2（1 renew + 1 probe）：%+v", len(round.Items), round.Items)
	}
	if round.Items[0].Kind != "renew" || round.Items[1].Kind != "probe" {
		t.Fatalf("条目种类顺序不对：%+v", round.Items)
	}
	if env.fake.Calls(testFileID) != 2 {
		t.Fatalf("取链调用次数 = %d，期望 2（入库 1 + 续期 1）", env.fake.Calls(testFileID))
	}

	// probe_record 落库（健康页「最近探测」）
	recs, err := env.st.LatestProbeRecords(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Result != health.ResultOK || recs[0].RoundID != round.ID {
		t.Fatalf("probe_record = %+v，期望 1 条 ok 且 round_id=%s", recs, round.ID)
	}
	// strm_link 最近检测结果
	l, err := env.st.GetStrmLink(context.Background(), env.item)
	if err != nil {
		t.Fatal(err)
	}
	if l.CheckResult != "ok" {
		t.Fatalf("strm_link.check_result = %q，期望 ok", l.CheckResult)
	}
	// 报告轮次落库（/reports 报告页读 report 表）
	reps, err := env.st.ListReports(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 1 || reps[0].ID != round.ID || !reps[0].OK {
		t.Fatalf("report 表 = %+v，期望 1 条 ok 且 id=%s", reps, round.ID)
	}
}

// 探测失败：本轮 OK=false，strm_link 记失败类型，probe_record 记 failed。
func TestPatrol_RunOnce_probeFailure(t *testing.T) {
	env := newPatrolEnv(t, 15*time.Minute) // 未到续期点
	pt := New(env.st, env.svc, env.rep, Config{
		Sample:  1,
		Limiter: fastLimiter(),
		probeFn: func(_ context.Context, _, _ string) probe.LinkResult {
			return probe.LinkResult{
				Status: 403, FailureKind: strm.FailureLinkInvalid,
				RequestedRange: "bytes=0-1023", ElapsedMS: 7,
			}
		},
		Now: func() time.Time { return env.now },
	})
	round, err := pt.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if round.OK {
		t.Fatalf("探测 403 后 round.OK 应为 false：%+v", round.Items)
	}
	if len(round.Items) != 1 || round.Items[0].Result != health.ResultFailed {
		t.Fatalf("items = %+v", round.Items)
	}
	l, _ := env.st.GetStrmLink(context.Background(), env.item)
	if l.CheckResult != strm.FailureLinkInvalid {
		t.Fatalf("strm_link.check_result = %q，期望 %s", l.CheckResult, strm.FailureLinkInvalid)
	}
	recs, _ := env.st.LatestProbeRecords(context.Background(), 10)
	if len(recs) != 1 || recs[0].Result != health.ResultFailed {
		t.Fatalf("probe_record = %+v", recs)
	}
}

// 未到续期点时不重取；redirect 模式不续期。
func TestPatrol_RunOnce_skipsNotDue(t *testing.T) {
	env := newPatrolEnv(t, 15*time.Minute)
	pt := New(env.st, env.svc, env.rep, Config{
		Sample:  1,
		Limiter: fastLimiter(),
		probeFn: playableProbe,
		Now:     func() time.Time { return env.now },
	})
	round, err := pt.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	for _, it := range round.Items {
		if it.Kind == "renew" {
			t.Fatalf("未到续期点不应续期：%+v", round.Items)
		}
	}
	if env.fake.Calls(testFileID) != 1 {
		t.Fatalf("取链调用次数 = %d，期望 1（仅入库）", env.fake.Calls(testFileID))
	}
}

// Loop 在 ctx 取消后退出（不阻塞）。
func TestPatrol_LoopStopsOnCancel(t *testing.T) {
	pt := New(nil, nil, nil, Config{
		Interval: time.Minute,
		sleep: func(ctx context.Context, _ time.Duration) error {
			return ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { pt.Loop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Loop 未在 ctx 取消后退出")
	}
}
