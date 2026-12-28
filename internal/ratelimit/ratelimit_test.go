package ratelimit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock 用于验证节流间隔与退避，不真的 sleep。
type fakeClock struct {
	mu   sync.Mutex
	now  time.Time
	last time.Duration // 最近一次 sleep 的时长（累加）
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d > 0 {
		c.now = c.now.Add(d)
	}
	c.last = d
	return nil
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) slept() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// 首调不等待，随后按 MinGap*(1+jitter*rand) 间隔串行。
func TestLimiter_spacing(t *testing.T) {
	clk := newFakeClock()
	l := New(Config{
		MinGap:      100 * time.Millisecond,
		Jitter:      0.5,
		Rand:        func() float64 { return 1 }, // 抖动取上界
		Now:         clk.Now,
		Sleep:       clk.Sleep,
		BackoffBase: time.Second,
		BackoffMax:  4 * time.Second,
	})

	var n int
	if err := l.Do(context.Background(), func() error { n++; return nil }); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if clk.slept() != 0 {
		t.Fatalf("首调不应等待，实际 %v", clk.slept())
	}

	// 第二次必须等到 next（150ms）
	if err := l.Do(context.Background(), func() error { n++; return nil }); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got := clk.slept(); got != 150*time.Millisecond {
		t.Fatalf("第二次等待 = %v，期望 150ms", got)
	}
	if n != 2 {
		t.Fatalf("fn 执行次数 = %d，期望 2", n)
	}
}

// 连续失败 → 退避指数增长并封顶；成功一次后清零。
func TestLimiter_backoff(t *testing.T) {
	clk := newFakeClock()
	l := New(Config{
		MinGap:      10 * time.Millisecond,
		Jitter:      0,
		Now:         clk.Now,
		Sleep:       clk.Sleep,
		BackoffBase: 100 * time.Millisecond,
		BackoffMax:  500 * time.Millisecond,
	})
	boom := errors.New("boom")
	wantSleeps := []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond}
	for i, want := range wantSleeps {
		_ = l.Do(context.Background(), func() error { return boom })
		if got := clk.slept(); got != want {
			t.Fatalf("第 %d 次失败后下一调的等待 = %v，期望 %v", i+1, got, want)
		}
	}
	if l.Failures() != 6 {
		t.Fatalf("Failures = %d，期望 6", l.Failures())
	}
	// 成功一次清零
	if err := l.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if l.Failures() != 0 {
		t.Fatalf("成功后 Failures = %d，期望 0", l.Failures())
	}
}

// 单并发：同一时刻最多一个 fn 在跑。
func TestLimiter_serial(t *testing.T) {
	l := New(Config{MinGap: 0, BackoffBase: time.Nanosecond, BackoffMax: time.Nanosecond})
	var running int32
	var peak int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.Do(context.Background(), func() error {
				cur := atomic.AddInt32(&running, 1)
				if cur > atomic.LoadInt32(&peak) {
					atomic.StoreInt32(&peak, cur)
				}
				time.Sleep(2 * time.Millisecond)
				atomic.AddInt32(&running, -1)
				return nil
			})
		}()
	}
	wg.Wait()
	if peak != 1 {
		t.Fatalf("并发峰值 = %d，期望 1（单并发）", peak)
	}
}

// 等待被 ctx 取消：不执行 fn，返回 ctx.Err()。
func TestLimiter_ctxCancel(t *testing.T) {
	clk := newFakeClock()
	l := New(Config{
		MinGap: 10 * time.Second, Jitter: 0,
		Now: clk.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			return ctx.Err() // 立即模拟取消
		},
		BackoffBase: time.Second, BackoffMax: time.Second,
	})
	if err := l.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if err := l.Do(ctx, func() error { called = true; return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Do err = %v，期望 context.Canceled", err)
	}
	if called {
		t.Fatal("ctx 取消后不应执行 fn")
	}
}
