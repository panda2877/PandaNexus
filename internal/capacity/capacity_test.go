package capacity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

type fakeProvider struct {
	total, used int64
	err         error
	calls       int
}

func (f *fakeProvider) Quota(context.Context) (int64, int64, error) {
	f.calls++
	return f.total, f.used, f.err
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "capacity.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// TestQuotaTTLFromStore 验证 BR-R1：TTL 判定以库里快照为准（新 Service 实例、进程内 map 为空，仍不重复调用）。
func TestQuotaTTLFromStore(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// 存储层的 captured_at 取真实时钟（InsertCapacitySnapshot 内部 nowRFC），
	// 所以测试时钟以当前时间为起点，只做偏移。
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	p := &fakeProvider{total: 1000, used: 400}
	svc := NewService(st, p, nil, nil, t.TempDir(), Config{QuotaTTL: 30 * time.Minute, Now: clock})

	// 首次：调用一次并落快照。
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("首次应调用 1 次，实际 %d", p.calls)
	}
	// 同实例，10 分钟后：未到期不重复调。
	now = now.Add(10 * time.Minute)
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("TTL 未到期不应重复调用，实际 %d", p.calls)
	}
	// 换一个全新 Service（模拟进程重启，内存 map 为空）：仍以库里 captured_at 为准，不重复调。
	svc2 := NewService(st, p, nil, nil, t.TempDir(), Config{QuotaTTL: 30 * time.Minute, Now: clock})
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("重启后 TTL 未到期仍不应重复调用，实际 %d", p.calls)
	}
	// 31 分钟后：到期重新调用。
	now = now.Add(31 * time.Minute)
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("TTL 到期应重新调用，实际 %d", p.calls)
	}
}

// TestQuotaFailureEntersTTL 验证失败也写入 no_signal 快照并计入 TTL（窗口内不再重试）。
func TestQuotaFailureEntersTTL(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	now := time.Now().UTC()
	p := &fakeProvider{err: errors.New("风控 590075")}
	svc := NewService(st, p, nil, nil, t.TempDir(), Config{QuotaTTL: 30 * time.Minute, Now: func() time.Time { return now }})

	out, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("首次应调用 1 次，实际 %d", p.calls)
	}
	var p115 *store.CapacitySnapshot
	for i := range out {
		if out[i].Target == Target115 {
			p115 = &out[i]
		}
	}
	if p115 == nil || p115.Signal != SignalNoSignal {
		t.Fatalf("失败应写 no_signal 快照，实际 %+v", p115)
	}
	if p115.Total != 0 || p115.Used != 0 || p115.Free != 0 {
		t.Fatalf("失败快照不得写假容量值: %+v", p115)
	}
	// 窗口内再采：不重试。
	now = now.Add(5 * time.Minute)
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("失败后 TTL 窗口内不应重试，实际 %d", p.calls)
	}
	// 换新实例也不重试（库里 no_signal 快照同样计 TTL）。
	svc2 := NewService(st, p, nil, nil, t.TempDir(), Config{QuotaTTL: 30 * time.Minute, Now: func() time.Time { return now }})
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("重启后失败快照仍在 TTL 窗口内，不应重试，实际 %d", p.calls)
	}
	// 到期后再试。
	now = now.Add(31 * time.Minute)
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("TTL 到期应重试，实际 %d", p.calls)
	}
}

// TestDiskThreshold 验证宿主盘 80/90 告警与恢复 resolve。
func TestDiskThreshold(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	mgr := health.NewManager(st, nil)
	svc := NewService(st, nil, nil, mgr, t.TempDir(), Config{})

	raise := func(usedPercent int64) {
		snap := store.CapacitySnapshot{Target: TargetDisk, Total: 1000, Used: usedPercent * 10, Free: (100 - usedPercent) * 10, Signal: SignalOK}
		svc.checkDiskThreshold(ctx, snap)
	}
	raise(79)
	if cur, _ := st.GetAlertState(ctx, "capacity:"+TargetDisk); cur.State == "open" {
		t.Fatalf("79%% 不应告警")
	}
	raise(85)
	cur, err := st.GetAlertState(ctx, "capacity:"+TargetDisk)
	if err != nil || cur.State != "open" || cur.Level != health.LevelWarning {
		t.Fatalf("85%% 应 warning，实际 state=%s level=%s err=%v", cur.State, cur.Level, err)
	}
	// 同一故障 open 期间不重复推（BR-7.8 去重，不升级级别）。
	raise(95)
	cur, _ = st.GetAlertState(ctx, "capacity:"+TargetDisk)
	if cur.State != "open" {
		t.Fatalf("告警 open 期间刷新后仍应 open，实际 %s", cur.State)
	}
	raise(50)
	cur, _ = st.GetAlertState(ctx, "capacity:"+TargetDisk)
	if cur.State != "resolved" {
		t.Fatalf("回落到 50%% 应 resolved，实际 %s", cur.State)
	}
	// 恢复后再打到 critical：应重新 open 且级别 critical。
	raise(95)
	cur, _ = st.GetAlertState(ctx, "capacity:"+TargetDisk)
	if cur.State != "open" || cur.Level != health.LevelCritical {
		t.Fatalf("95%% 应 critical，实际 state=%s level=%s", cur.State, cur.Level)
	}
}

// TestQuotaThreshold 验证网盘配额阈值告警（≥80 warning、≥90 critical、回落 resolve），且 total<=0 不告警。
func TestQuotaThreshold(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	mgr := health.NewManager(st, nil)
	svc := NewService(st, nil, nil, mgr, t.TempDir(), Config{})

	snap := func(target string, total, used int64, signal string) store.CapacitySnapshot {
		return store.CapacitySnapshot{Target: target, Total: total, Used: used, Free: total - used, Signal: signal, CapturedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	key := "capacity:" + Target115
	// no_signal / total=0 不告警
	svc.checkQuotaThreshold(ctx, snap(Target115, 0, 0, SignalNoSignal))
	svc.checkQuotaThreshold(ctx, snap(Target115, 0, 0, SignalOK))
	if cur, _ := st.GetAlertState(ctx, key); cur.State == "open" {
		t.Fatalf("total<=0 不应告警")
	}
	svc.checkQuotaThreshold(ctx, snap(Target115, 1000, 850, SignalOK))
	cur, _ := st.GetAlertState(ctx, key)
	if cur.State != "open" || cur.Level != health.LevelWarning {
		t.Fatalf("配额 85%% 应 warning，实际 %s/%s", cur.State, cur.Level)
	}
	// open 期间去重（BR-7.8）
	svc.checkQuotaThreshold(ctx, snap(Target115, 1000, 920, SignalOK))
	cur, _ = st.GetAlertState(ctx, key)
	if cur.State != "open" {
		t.Fatalf("配额告警 open 期间应保持 open，实际 %s", cur.State)
	}
	svc.checkQuotaThreshold(ctx, snap(Target115, 1000, 300, SignalOK))
	cur, _ = st.GetAlertState(ctx, key)
	if cur.State != "resolved" {
		t.Fatalf("配额回落应 resolved，实际 %s", cur.State)
	}
	svc.checkQuotaThreshold(ctx, snap(Target115, 1000, 920, SignalOK))
	cur, _ = st.GetAlertState(ctx, key)
	if cur.State != "open" || cur.Level != health.LevelCritical {
		t.Fatalf("配额 92%% 应 critical，实际 %s/%s", cur.State, cur.Level)
	}
}

// TestIndexSnapshot 验证索引统计（文件数 + strm 数）。
func TestIndexSnapshot(t *testing.T) {
	dir := t.TempDir()
	for name, size := range map[string]int{
		"a.strm":         120,
		"sub/b.strm":     340,
		"sub/deep/c.mp4": 5000,
		"sub/deep/d.nfo": 10,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(nil, nil, nil, nil, dir, Config{})
	snap, err := svc.indexSnapshot(context.Background())
	if err != nil {
		t.Fatalf("indexSnapshot: %v", err)
	}
	if snap.Signal != SignalOK || snap.Total != 5470 {
		t.Fatalf("索引体积不对: %+v", snap)
	}
	if !strings.Contains(snap.Detail, "文件 4 个") || !strings.Contains(snap.Detail, "strm 2 个") {
		t.Fatalf("索引条目数描述不对: %q", snap.Detail)
	}
}

// TestLoopStopsOnCancel 验证周期采集器 ctx 取消后退出，且首采立即执行。
func TestLoopStopsOnCancel(t *testing.T) {
	st := newTestStore(t)
	dir := t.TempDir()
	svc := NewService(st, nil, nil, nil, dir, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Loop(ctx, 10*time.Millisecond); close(done) }()
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Loop 未随 ctx 取消退出")
	}
	list, _ := st.LatestCapacity(context.Background())
	if len(list) == 0 {
		t.Fatal("Loop 首采应写入快照")
	}
}
