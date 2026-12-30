package patrol

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/config"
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

// 重置回 redirect 后，巡检不再把它当 direct 续期（即使时间超过原 expires_at）。
func TestPatrol_RunOnce_skipsResetDirect(t *testing.T) {
	env := newPatrolEnv(t, 15*time.Minute)
	ctx := context.Background()
	if _, err := env.st.UpdateMediaItemPickcodeAndFileID(ctx, env.item, "pc-patrol", ""); err != nil {
		t.Fatal(err)
	}
	svc, err := library.NewService(env.st, env.fake, library.Config{
		Root:        env.root,
		PlayBaseURL: "http://entry.test:60725/play",
		Now:         func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.ResetDirectToRedirect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reset != 1 {
		t.Fatalf("重置统计 = %+v，期望 reset=1", res)
	}
	// 推到原 expires_at 之后。
	env.now = env.now.Add(24 * time.Hour)
	pt := New(env.st, svc, env.rep, Config{
		Sample:  1,
		Limiter: fastLimiter(),
		probeFn: playableProbe,
		Now:     func() time.Time { return env.now },
	})
	round, err := pt.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	for _, it := range round.Items {
		if it.Kind == "renew" {
			t.Fatalf("redirect 条目不应触发续期：%+v", round.Items)
		}
	}
	if env.fake.Calls(testFileID) != 1 {
		t.Fatalf("取链调用次数 = %d，期望 1（仅入库，无续期取链）", env.fake.Calls(testFileID))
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

// ratioEnv 是失效比例告警测试的环境：一组 redirect 链路（不触发续期）+ 假通知器。
type ratioEnv struct {
	st   *store.Store
	fake *health.FakeNotifier
	mgr  *health.Manager
	now  time.Time
}

func newRatioEnv(t *testing.T, results ...string) *ratioEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratio.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	env := &ratioEnv{st: st, now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	env.fake = health.NewFakeNotifier("fake")
	env.mgr = health.NewManager(st, []health.Notifier{env.fake})
	for i, res := range results {
		title := fmt.Sprintf("条目 %d", i+1)
		id, err := st.InsertMediaItem(ctx, store.MediaItem{
			Kind: "movie", Title: title, Year: 2025, Category: "科幻", State: library.StateIndexed,
			P115FileID: fmt.Sprintf("f-r%d", i+1), P115Pickcode: fmt.Sprintf("pc-r%d", i+1),
			StrmRelPath: fmt.Sprintf("电影/科幻/%s (2025)/%s (2025).strm", title, title),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertStrmLink(ctx, store.Link{
			MediaItemID: id, Pickcode: fmt.Sprintf("pc-r%d", i+1), Mode: library.ModeRedirect,
			URL: "https://cdn.example.invalid/x", URLHash: fmt.Sprintf("h-r%d", i),
			CheckResult: res,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

// invalidProbe 模拟探测失败（直链失效）。
func invalidProbe(_ context.Context, _, _ string) probe.LinkResult {
	return probe.LinkResult{
		Status: 403, FailureKind: strm.FailureLinkInvalid,
		RequestedRange: "bytes=0-1023", ElapsedMS: 4,
	}
}

// 失效比例超阈值 → 落 critical 告警（BR-5.4）。
func TestPatrol_InvalidRatioRaisesCriticalAlert(t *testing.T) {
	env := newRatioEnv(t, strm.FailureLinkInvalid, strm.FailureLinkInvalid)
	pt := New(env.st, nil, nil, Config{
		Sample: 10, Limiter: fastLimiter(), probeFn: invalidProbe,
		Alerts: env.mgr, InvalidRatioThreshold: 0.01,
		Now: func() time.Time { return env.now },
	})
	if _, err := pt.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	cur, err := env.st.GetAlertState(context.Background(), InvalidRatioAlertKey)
	if err != nil {
		t.Fatalf("未落失效比例告警: %v", err)
	}
	if cur.State != "open" || cur.Level != health.LevelCritical {
		t.Fatalf("alert_state = %+v，期望 open/critical", cur)
	}
	if len(env.fake.Sent) != 1 {
		t.Fatalf("通知数 = %d，期望 1", len(env.fake.Sent))
	}
	if env.fake.Sent[0].DedupeKey != InvalidRatioAlertKey || env.fake.Sent[0].Level != health.LevelCritical {
		t.Errorf("通知内容 = %+v", env.fake.Sent[0])
	}
}

// 失效比例正常 → 不告警。
func TestPatrol_InvalidRatioNormalNoAlert(t *testing.T) {
	env := newRatioEnv(t, "ok", "ok")
	pt := New(env.st, nil, nil, Config{
		Sample: 10, Limiter: fastLimiter(), probeFn: playableProbe,
		Alerts: env.mgr, InvalidRatioThreshold: 0.01,
		Now: func() time.Time { return env.now },
	})
	if _, err := pt.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if _, err := env.st.GetAlertState(context.Background(), InvalidRatioAlertKey); err == nil {
		t.Fatal("比例正常不应落告警")
	}
	if len(env.fake.Sent) != 0 {
		t.Fatalf("比例正常不应发通知：%+v", env.fake.Sent)
	}
}

// 比例回落到阈值以下 → 告警被关闭（resolve）。
func TestPatrol_InvalidRatioAlertResolvedAfterRecovery(t *testing.T) {
	env := newRatioEnv(t, strm.FailureLinkInvalid)
	fail := New(env.st, nil, nil, Config{
		Sample: 10, Limiter: fastLimiter(), probeFn: invalidProbe,
		Alerts: env.mgr, InvalidRatioThreshold: 0.01,
		Now: func() time.Time { return env.now },
	})
	if _, err := fail.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	cur, err := env.st.GetAlertState(context.Background(), InvalidRatioAlertKey)
	if err != nil || cur.State != "open" {
		t.Fatalf("首轮应落 open 告警：%+v err=%v", cur, err)
	}

	// 第二轮：探测恢复 → 比例 0 → 关闭告警。
	ok := New(env.st, nil, nil, Config{
		Sample: 10, Limiter: fastLimiter(), probeFn: playableProbe,
		Alerts: env.mgr, InvalidRatioThreshold: 0.01,
		Now: func() time.Time { return env.now },
	})
	if _, err := ok.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	cur, err = env.st.GetAlertState(context.Background(), InvalidRatioAlertKey)
	if err != nil {
		t.Fatalf("读取告警失败: %v", err)
	}
	if cur.State != "resolved" {
		t.Fatalf("回落后告警应 resolved：%+v", cur)
	}
	resolved := false
	for _, m := range env.fake.Sent {
		if m.DedupeKey == InvalidRatioAlertKey && strings.HasPrefix(m.Title, "[恢复]") {
			resolved = true
		}
	}
	if !resolved {
		t.Errorf("未见恢复通知：%+v", env.fake.Sent)
	}
}

// BR-5 待办 #4：默认阈值常量必须与 config 默认值一致，且 New 在未配置时回落到该默认值。
func TestInvalidRatioThresholdDefaultsConsistent(t *testing.T) {
	const want = 0.01
	if DefaultInvalidRatioThreshold != want {
		t.Fatalf("DefaultInvalidRatioThreshold = %v，期望 %v（1%%）", DefaultInvalidRatioThreshold, want)
	}
	if got := config.Default().Playback.InvalidAlertRatio; got != DefaultInvalidRatioThreshold {
		t.Fatalf("config 默认 %v 与 patrol 默认 %v 不一致", got, DefaultInvalidRatioThreshold)
	}
	pt := New(nil, nil, nil, Config{})
	if pt.cfg.InvalidRatioThreshold != want {
		t.Fatalf("New 未配置阈值时回落 = %v，期望 %v", pt.cfg.InvalidRatioThreshold, want)
	}
}

// 阈值粒度（按 2026-12-30 xibei16g 实测 182 条已检测链路复核）：
// 严格大于才告警 —— 1/182 = 0.55% 不告警，2/182 = 1.10% 告警。
// 这样单条偶发失效不会升级成库级 critical（单条由巡检降级/续期恢复兜住），
// 也不会像 2% 那样要 4 条失效才报。
func TestPatrol_InvalidRatioThresholdGranularity(t *testing.T) {
	cases := []struct {
		name    string
		total   int
		invalid int
		want    bool
	}{
		{"1/182=0.55% 不告警", 182, 1, false},
		{"2/182=1.10% 告警", 182, 2, true},
		{"0/182 不告警", 182, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newRatioCountEnv(t, tc.total, tc.invalid)
			pt := New(env.st, nil, nil, Config{
				Sample: 1, Limiter: fastLimiter(), probeFn: playableProbe,
				Alerts: env.mgr, InvalidRatioThreshold: DefaultInvalidRatioThreshold,
				Now: func() time.Time { return env.now },
			})
			// 直接算比例（不跑 RunOnce，避免抽检改写 check_result 干扰计数）。
			pt.checkInvalidRatio(context.Background())
			cur, err := env.st.GetAlertState(context.Background(), InvalidRatioAlertKey)
			if tc.want {
				if err != nil || cur.State != "open" || cur.Level != health.LevelCritical {
					t.Fatalf("期望落 open/critical 告警，got state=%+v err=%v", cur, err)
				}
			} else if err == nil && cur.State == "open" {
				t.Fatalf("不应告警，got %+v", cur)
			}
		})
	}
}

// newRatioCountEnv 构造 total 条已检测链路，其中前 invalid 条为 link_invalid，其余为 ok。
func newRatioCountEnv(t *testing.T, total, invalid int) *ratioEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratio-granularity.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	env := &ratioEnv{st: st, now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	env.fake = health.NewFakeNotifier("fake")
	env.mgr = health.NewManager(st, []health.Notifier{env.fake})
	for i := 0; i < total; i++ {
		res := store.LinkCheckOK
		if i < invalid {
			res = store.LinkCheckLinkInvalid
		}
		title := fmt.Sprintf("条目 %d", i+1)
		id, err := st.InsertMediaItem(ctx, store.MediaItem{
			Kind: "movie", Title: title, Year: 2025, Category: "科幻", State: library.StateIndexed,
			P115FileID: fmt.Sprintf("f-g%d", i+1), P115Pickcode: fmt.Sprintf("pc-g%d", i+1),
			StrmRelPath: fmt.Sprintf("电影/科幻/%s (2025)/%s (2025).strm", title, title),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertStrmLink(ctx, store.Link{
			MediaItemID: id, Pickcode: fmt.Sprintf("pc-g%d", i+1), Mode: library.ModeRedirect,
			URL: "https://cdn.example.invalid/x", URLHash: fmt.Sprintf("h-g%d", i),
			CheckResult: res,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return env
}
