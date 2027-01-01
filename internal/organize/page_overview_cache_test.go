package organize

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type slowLister struct {
	delay   time.Duration
	version atomic.Int32
}

func (l *slowLister) List(ctx context.Context, dir string) ([]InboxEntry, error) {
	v := l.version.Load()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(l.delay):
	}
	return []InboxEntry{{Path: dir + "/片" + string(rune('A'+v%26)) + ".mkv", Name: "片" + string(rune('A'+v%26)) + ".mkv"}}, nil
}

func TestOverviewForPageFallsBackFastOnSlowLister(t *testing.T) {
	s := NewService(nil, nil, nil, Config{InboxDir: "待整理"})
	slow := &slowLister{delay: 350 * time.Millisecond}
	s.SetLister(slow)
	// 同步预算 50ms，列举器 350ms：首次应立刻走后台缓存分支返回（远小于 350ms）
	s.pageInboxSyncTimeout = 50 * time.Millisecond

	t0 := time.Now()
	ov1, note1, ar1, err := s.OverviewForPage(t.Context())
	el := time.Since(t0)
	if err != nil || el > 200*time.Millisecond {
		t.Fatalf("first page overview blocked too long: %v err=%v", el, err)
	}
	if !ar1 || note1 == "" {
		t.Fatalf("expected autoRefresh & note on initial background load: ar=%v note=%q", ar1, note1)
	}
	_ = ov1

	// 等后台 350ms 拉取完成写缓存
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.inboxCacheMu.Lock()
		ready := s.inboxCacheReady
		s.inboxCacheMu.Unlock()
		if ready {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 清掉 autoRefresh 校验逻辑：缓存已 ready 但不满 10s? 不满 10s 直接 cacheFresh 返回实时缓存无 note
	ov2, note2, _, err := s.OverviewForPage(t.Context())
	if err != nil || len(ov2.Pending) != 1 || note2 != "" {
		t.Fatalf("cached overview after bg refresh failed: len=%d note=%q err=%v", len(ov2.Pending), note2, err)
	}
	if ov2.PendingCount != 1 {
		t.Fatalf("pending count mismatch: %+v", ov2)
	}
}
