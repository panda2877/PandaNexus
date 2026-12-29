// p115_pace.go 115 请求节流器：把 p115_mover.go 里的读/写最小间隔 + 抖动抽成可复用组件，
// 供 P115Mover（BR-3 整理）与 /netdisk 目录浏览 API 共用同一实例（两个入口共享节奏才不会击穿）。
package organize

import (
	"context"
	"math/rand"
	"sync"
	"time"
)

// PacerConfig 是 Pacer 配置；字段语义与 P115MoverConfig 一致。
type PacerConfig struct {
	MinReadGap  time.Duration                                    // 只读请求最小间隔，默认 1s（≤1 req/s）
	MinWriteGap time.Duration                                    // 写操作最小间隔，默认 3s（相邻写 ≥3s）
	Jitter      float64                                          // 间隔抖动比例 0..0.5，默认 0.5
	Now         func() time.Time                                 // 默认 time.Now（测试注入）
	Sleep       func(ctx context.Context, d time.Duration) error // 默认 ctx-aware sleep（测试注入）
}

// Pacer 按「上次同类别请求时间 + 最小间隔 + 抖动」节流；同类别请求串行化。
type Pacer struct {
	minRead   time.Duration
	minWrite  time.Duration
	jitter    float64
	now       func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error
	mu        sync.Mutex
	lastRead  time.Time
	lastWrite time.Time
}

// NewPacer 构造节流器并填充默认值。
func NewPacer(cfg PacerConfig) *Pacer {
	minRead := cfg.MinReadGap
	if minRead <= 0 {
		minRead = time.Second
	}
	minWrite := cfg.MinWriteGap
	if minWrite <= 0 {
		minWrite = 3 * time.Second
	}
	jitter := cfg.Jitter
	if jitter <= 0 {
		jitter = 0.5
	}
	if jitter > 0.5 {
		jitter = 0.5
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	return &Pacer{
		minRead:  minRead,
		minWrite: minWrite,
		jitter:   jitter,
		now:      now,
		sleep:    sleep,
	}
}

// Wait 在发请求前按读/写类别等待最小间隔 + 抖动（首请求不等待）。
// 持锁串行化同一 Pacer 的所有请求，避免并发请求触发风控。
func (p *Pacer) Wait(ctx context.Context, write bool) error {
	gap := p.minRead
	if write {
		gap = p.minWrite
	}
	if gap <= 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	last := &p.lastRead
	if write {
		last = &p.lastWrite
	}
	if !last.IsZero() {
		want := time.Duration(float64(gap) * (1 + p.jitter*rand.Float64()))
		wait := want - p.now().Sub(*last)
		if wait > 0 {
			if err := p.sleep(ctx, wait); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	*last = p.now()
	return nil
}
