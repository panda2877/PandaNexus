// Package ratelimit 实现 BR-R1（115 风控优先）要求的外部请求节流：
// 单并发、最小间隔 + 随机抖动、连续失败指数退避。
//
// 使用场景：
//   - 取链（linkprovider.P115Provider）：同一进程内对 115 取链接口的调用串行化；
//   - 巡检探测（internal/patrol）：抽检请求同样串行 + 抖动，不做全库高频 HEAD。
package ratelimit

import (
	"context"
	"math/rand"
	"sync"
	"time"
)

// Config 是节流参数。零值可由 DefaultConfig 补齐。
type Config struct {
	MinGap      time.Duration // 两次请求最小间隔（不含抖动），0 = 只保单并发
	Jitter      float64       // 抖动比例 [0,1]：实际间隔 ∈ [MinGap, MinGap*(1+Jitter)]
	BackoffBase time.Duration // 首次失败退避
	BackoffMax  time.Duration // 退避上限
	Now         func() time.Time
	Sleep       func(ctx context.Context, d time.Duration) error
	Rand        func() float64 // [0,1)
}

// DefaultConfig 是保守默认值：约 0.8s~1.2s 一次，失败退避 20s 起步、上限 10min。
func DefaultConfig() Config {
	return Config{
		MinGap:      800 * time.Millisecond,
		Jitter:      0.5,
		BackoffBase: 20 * time.Second,
		BackoffMax:  10 * time.Minute,
	}
}

// Limiter 是单并发 + 间隔抖动 + 失败退避的节流器。
// 并发安全；Do 内的 fn 串行执行（同一时刻最多一个调用在跑）。
type Limiter struct {
	cfg Config
	sem chan struct{}

	mu    sync.Mutex
	next  time.Time
	fails int
}

// New 构造节流器并补齐默认值。
func New(cfg Config) *Limiter {
	if cfg.MinGap < 0 {
		cfg.MinGap = 0
	}
	if cfg.Jitter < 0 {
		cfg.Jitter = 0
	}
	if cfg.Jitter > 1 {
		cfg.Jitter = 1
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 20 * time.Second
	}
	if cfg.BackoffMax < cfg.BackoffBase {
		cfg.BackoffMax = cfg.BackoffBase
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Float64
	}
	return &Limiter{cfg: cfg, sem: make(chan struct{}, 1)}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Do 串行执行一次外部请求：
//  1. 抢唯一令牌（单并发，等不到 ctx 取消则返回 ctx.Err()）；
//  2. 等到 next（上一请求结束 + 间隔/退避）后执行 fn；
//  3. 成功清零连续失败计数；失败则退避翻倍（封顶 BackoffMax）；
//  4. 下次可发起时间 = 现在 + 间隔（或退避）+ 抖动。
//
// fn 返回的 error 原样返回；等待被 ctx 取消时返回 ctx.Err() 且不执行 fn。
func (l *Limiter) Do(ctx context.Context, fn func() error) error {
	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.sem }()

	l.mu.Lock()
	wait := l.next.Sub(l.cfg.Now())
	l.mu.Unlock()
	if wait > 0 {
		if err := l.cfg.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	err := fn()

	l.mu.Lock()
	base := l.cfg.MinGap
	if err != nil {
		l.fails++
		base = l.cfg.BackoffBase
		for i := 1; i < l.fails && base < l.cfg.BackoffMax; i++ {
			base *= 2
		}
		if base > l.cfg.BackoffMax {
			base = l.cfg.BackoffMax
		}
	} else {
		l.fails = 0
	}
	gap := time.Duration(float64(base) * (1 + l.cfg.Jitter*l.cfg.Rand()))
	l.next = l.cfg.Now().Add(gap)
	l.mu.Unlock()
	return err
}

// Failures 返回当前连续失败次数。
func (l *Limiter) Failures() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fails
}

// Pending 返回距离下次可发起请求还需等待的时长（已可发则 0）。
func (l *Limiter) Pending() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.next.Sub(l.cfg.Now())
	if d < 0 {
		return 0
	}
	return d
}
