package capacity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func newCapStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "capacity.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return st
}

type fakeQuota struct {
	calls int32
	total int64
	used  int64
	err   error
}

func (f *fakeQuota) Quota(context.Context) (int64, int64, error) {
	atomic.AddInt32(&f.calls, 1)
	return f.total, f.used, f.err
}

func (f *fakeQuota) count() int { return int(atomic.LoadInt32(&f.calls)) }

func findSnap(snaps []store.CapacitySnapshot, target string) (store.CapacitySnapshot, bool) {
	for _, s := range snaps {
		if s.Target == target {
			return s, true
		}
	}
	return store.CapacitySnapshot{}, false
}

func TestQuotaTTLCacheAndRestartPersistence(t *testing.T) {
	ctx := context.Background()
	st := newCapStore(t)
	root := t.TempDir()
	now := time.Now()
	clock := func() time.Time { return now }

	p := &fakeQuota{total: 1000, used: 500}
	svc := NewService(st, p, nil, nil, root, Config{QuotaTTL: 30 * time.Minute, Now: clock})
	snaps, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	got, ok := findSnap(snaps, Target115)
	if !ok || got.Signal != SignalOK || got.Total != 1000 || got.Used != 500 || got.Free != 500 {
		t.Fatalf("首次配额快照异常: %+v ok=%v", got, ok)
	}
	if p.count() != 1 {
		t.Fatalf("首次调用次数 = %d, want 1", p.count())
	}
	// TTL 内再次采集：不重复调 provider。
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot#2: %v", err)
	}
	if p.count() != 1 {
		t.Fatalf("TTL 内重复调用 provider: calls=%d, want 1", p.count())
	}
	// 模拟进程重启：新 Service 读快照表 captured_at 判定 TTL，重启不打断缓存节奏。
	p2 := &fakeQuota{total: 1000, used: 500}
	svc2 := NewService(st, p2, nil, nil, root, Config{QuotaTTL: 30 * time.Minute, Now: clock})
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot restart: %v", err)
	}
	if p2.count() != 0 {
		t.Fatalf("重启后 TTL 内重复调用 provider: calls=%d, want 0", p2.count())
	}
	// TTL 到期后再调。
	now = now.Add(31 * time.Minute)
	if _, err := svc2.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot after ttl: %v", err)
	}
	if p2.count() != 1 {
		t.Fatalf("TTL 到期后未再调 provider: calls=%d, want 1", p2.count())
	}
}

func TestQuotaProviderErrorIsNoSignal(t *testing.T) {
	ctx := context.Background()
	st := newCapStore(t)
	svc := NewService(st, &fakeQuota{err: errors.New("接口待实测")}, nil, nil, t.TempDir(), Config{})
	snaps, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	got, ok := findSnap(snaps, Target115)
	if !ok {
		t.Fatalf("缺少 115 快照")
	}
	if got.Signal != SignalNoSignal {
		t.Fatalf("配额报错必须标 no_signal，got signal=%q", got.Signal)
	}
	if !strings.Contains(got.Detail, "无信号源") {
		t.Fatalf("detail 未标注无信号源: %q", got.Detail)
	}
	// 未配置的夸克适配器同样标 no_signal。
	q, ok := findSnap(snaps, TargetQuark)
	if !ok || q.Signal != SignalNoSignal {
		t.Fatalf("未配置适配器应标 no_signal: %+v ok=%v", q, ok)
	}
}

func TestQuotaAdaptersAreNoSignalUntilM11(t *testing.T) {
	ctx := context.Background()
	for name, p := range map[string]QuotaProvider{
		"115":   NewP115QuotaProvider("cookie-115"),
		"quark": NewQuarkQuotaProvider("cookie-quark"),
	} {
		total, used, err := p.Quota(ctx)
		if err == nil {
			t.Fatalf("%s 适配器 M-11 未实测不得伪造配额成功返回: total=%d used=%d", name, total, used)
		}
		if total != 0 || used != 0 {
			t.Fatalf("%s 适配器不应返回伪造数值: total=%d used=%d", name, total, used)
		}
		if !strings.Contains(err.Error(), "M-11") {
			t.Fatalf("%s 适配器错误应说明阻塞在 M-11: %v", name, err)
		}
	}
}

func fakeStatfsPercent(pct uint64) func(string, *syscall.Statfs_t) error {
	return func(_ string, st *syscall.Statfs_t) error {
		const blocks = uint64(1000)
		used := blocks * pct / 100
		free := blocks - used
		st.Bsize = 4096
		st.Blocks = blocks
		st.Bfree = free
		st.Bavail = free
		return nil
	}
}

func TestDiskThresholdWarningCriticalAndResolve(t *testing.T) {
	ctx := context.Background()
	st := newCapStore(t)
	mgr := health.NewManager(st, nil)
	pct := uint64(85)
	svc := NewService(st, nil, nil, mgr, t.TempDir(), Config{
		WarnPercent: 80, CriticalPercent: 90,
	})
	svc.statfs = func(path string, buf *syscall.Statfs_t) error {
		return fakeStatfsPercent(pct)(path, buf)
	}
	key := "capacity:host_disk"

	// ≥80% → warning
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot 85%%: %v", err)
	}
	a, err := st.GetAlertState(ctx, key)
	if err != nil {
		t.Fatalf("GetAlertState: %v", err)
	}
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("85%% 应开 warning 告警: %+v", a)
	}

	// ≥90% → 升级 critical
	pct = 95
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot 95%%: %v", err)
	}
	a, err = st.GetAlertState(ctx, key)
	if err != nil {
		t.Fatalf("GetAlertState: %v", err)
	}
	if a.State != "open" || a.Level != health.LevelCritical {
		t.Fatalf("95%% 应升级 critical 告警: %+v", a)
	}

	// 回落 → resolve
	pct = 50
	if _, err := svc.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot 50%%: %v", err)
	}
	a, err = st.GetAlertState(ctx, key)
	if err != nil {
		t.Fatalf("GetAlertState: %v", err)
	}
	if a.State != "resolved" {
		t.Fatalf("回落应关闭告警: %+v", a)
	}
}

func TestIndexSnapshotCountsStrm(t *testing.T) {
	ctx := context.Background()
	st := newCapStore(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"a.strm":        "aaaa",
		"sub/b.strm":    "bbb",
		"sub/movie.nfo": "ccccc",
	}
	for rel, body := range files {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(st, nil, nil, nil, root, Config{})
	snaps, err := svc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	got, ok := findSnap(snaps, TargetIndex)
	if !ok {
		t.Fatalf("缺少 library_index 快照")
	}
	if got.Signal != SignalOK || got.Total != 12 {
		t.Fatalf("索引快照异常: %+v", got)
	}
	if !strings.Contains(got.Detail, "strm 2 个") || !strings.Contains(got.Detail, "文件 3 个") {
		t.Fatalf("索引 detail 未统计 strm/文件数: %q", got.Detail)
	}
}

func TestSnapshotConcurrentNoRace(t *testing.T) {
	ctx := context.Background()
	st := newCapStore(t)
	p := &fakeQuota{total: 100, used: 10}
	svc := NewService(st, p, nil, nil, t.TempDir(), Config{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Snapshot(ctx); err != nil {
				t.Errorf("Snapshot: %v", err)
			}
		}()
	}
	wg.Wait()
	if p.count() != 1 {
		t.Fatalf("并发采集 TTL 内重复调 provider: calls=%d, want 1", p.count())
	}
}

func TestLoopInitialCollectAndGracefulExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := newCapStore(t)
	svc := NewService(st, nil, nil, nil, t.TempDir(), Config{})
	done := make(chan struct{})
	go func() {
		svc.Loop(ctx, time.Hour)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		snaps, err := st.LatestCapacity(context.Background())
		if err == nil && len(snaps) >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Loop 启动后未完成首次采集: len=%d err=%v", len(snaps), err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("Loop 未在 ctx 取消后退出")
	}
}
