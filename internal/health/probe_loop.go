package health

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"pandanexus/internal/store"
)

// ProbeSpec 是一个周期探测项：按 Kind 对应的周期调度，失败指数退避（BR-R1）。
type ProbeSpec struct {
	Name     string
	Kind     string        // KindAlive | KindFunction | KindDeep
	Interval time.Duration // 0 = 按 Kind 取 LoopConfig 的默认周期
	AlertKey string        // 告警去重键；空 = "probe:" + Name
	Prober   Prober
}

// LoopConfig 是周期巡检器配置。
type LoopConfig struct {
	AliveInterval    time.Duration // 默认 60s
	FunctionInterval time.Duration // 默认 5min
	DeepInterval     time.Duration // 默认 10min
	BackoffBase      time.Duration // 失败退避起始，默认 30s
	BackoffMax       time.Duration // 失败退避封顶，默认 10min
	Now              func() time.Time
	sleep            func(ctx context.Context, d time.Duration) error // 测试注入
	OnResult         func(ProbeResult)                                // 每轮结果回调（可选）
}

// ProbeLoop 按周期调度探测项：落 probe_record、失败/恢复时经 Manager 发/关告警。
type ProbeLoop struct {
	mgr   *Manager
	specs []ProbeSpec
	cfg   LoopConfig

	mu    sync.Mutex
	fails map[string]int // target → 连续失败次数（指数退避用）
}

// NewProbeLoop 构造巡检器；同时把每个探测项注册到 Manager（供 ProbeOnce/交叉验证复用）。
func NewProbeLoop(mgr *Manager, specs []ProbeSpec, cfg LoopConfig) *ProbeLoop {
	if mgr == nil {
		mgr = NewManager(nil, nil)
	}
	if cfg.AliveInterval <= 0 {
		cfg.AliveInterval = 60 * time.Second
	}
	if cfg.FunctionInterval <= 0 {
		cfg.FunctionInterval = 5 * time.Minute
	}
	if cfg.DeepInterval <= 0 {
		cfg.DeepInterval = 10 * time.Minute
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 30 * time.Second
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.sleep == nil {
		cfg.sleep = sleepCtx
	}
	l := &ProbeLoop{mgr: mgr, specs: append([]ProbeSpec(nil), specs...), cfg: cfg, fails: map[string]int{}}
	for _, sp := range l.specs {
		if sp.Prober != nil {
			mgr.Register(sp.Name, sp.Kind, sp.Prober)
		}
	}
	return l
}

// Specs 返回已注册的探测项（只读副本）。
func (l *ProbeLoop) Specs() []ProbeSpec { return append([]ProbeSpec(nil), l.specs...) }

// intervalOf 返回该探测项的基础周期。
func (l *ProbeLoop) intervalOf(sp ProbeSpec) time.Duration {
	if sp.Interval > 0 {
		return sp.Interval
	}
	switch sp.Kind {
	case KindFunction:
		return l.cfg.FunctionInterval
	case KindDeep:
		return l.cfg.DeepInterval
	default:
		return l.cfg.AliveInterval
	}
}

func (l *ProbeLoop) alertKey(sp ProbeSpec) string {
	if sp.AlertKey != "" {
		return sp.AlertKey
	}
	return "probe:" + sp.Name
}

// nextDelay 计算下一次执行前的等待：成功/无信号按基础周期；失败按连续失败次数指数退避（封顶 BackoffMax）。
func (l *ProbeLoop) nextDelay(sp ProbeSpec, res ProbeResult) time.Duration {
	base := l.intervalOf(sp)
	if res.Result != ResultFailed && res.Result != ResultTimeout {
		return base
	}
	l.mu.Lock()
	n := l.fails[sp.Name]
	l.mu.Unlock()
	if n < 1 {
		n = 1
	}
	start := base
	if l.cfg.BackoffBase > start {
		start = l.cfg.BackoffBase
	}
	d := start
	for i := 1; i < n; i++ {
		if d >= l.cfg.BackoffMax {
			break
		}
		d *= 2
	}
	if d > l.cfg.BackoffMax {
		d = l.cfg.BackoffMax
	}
	return d
}

// RunOnce 立即顺序执行所有探测项一次（测试/手动巡检用）。
func (l *ProbeLoop) RunOnce(ctx context.Context) []ProbeResult {
	out := make([]ProbeResult, 0, len(l.specs))
	for _, sp := range l.specs {
		res := l.runOne(ctx, sp)
		out = append(out, res)
		if l.cfg.OnResult != nil {
			l.cfg.OnResult(res)
		}
	}
	return out
}

// runOne 执行单个探测项：落 probe_record，失败/恢复时 Raise/Resolve 告警（去重键稳定）。
func (l *ProbeLoop) runOne(ctx context.Context, sp ProbeSpec) ProbeResult {
	start := l.cfg.Now()
	var res ProbeResult
	if sp.Prober == nil {
		res = ProbeResult{Result: ResultNoSignal, Detail: "未注册探测函数"}
	} else {
		res = sp.Prober(ctx)
	}
	res.Target = sp.Name
	if res.Kind == "" {
		res.Kind = sp.Kind
	}
	if res.Result == "" {
		res.Result = ResultNoSignal
	}
	if res.ElapsedMS == 0 {
		res.ElapsedMS = l.cfg.Now().Sub(start).Milliseconds()
	}
	now := l.cfg.Now().UTC()
	if l.mgr != nil && l.mgr.st != nil {
		round := l.mgr.roundID
		if round == "" {
			round = now.Format("20060102T150405")
		}
		if err := l.mgr.st.InsertProbeRecord(ctx, store.ProbeRecord{
			RoundID: round, Target: res.Target, Kind: res.Kind, Result: res.Result,
			ElapsedMS: res.ElapsedMS, Detail: res.Detail, Raw: res.Raw,
		}); err != nil {
			log.Printf("health: 写探测记录失败（%s）: %v", sp.Name, err)
		}
	}
	key := l.alertKey(sp)
	switch res.Result {
	case ResultFailed, ResultTimeout:
		l.mu.Lock()
		l.fails[sp.Name]++
		l.mu.Unlock()
		if l.mgr != nil {
			level := LevelWarning
			if sp.Kind == KindAlive {
				level = LevelCritical
			}
			detail := fmt.Sprintf("探测 %s 结果 %s：%s（时间 %s）", sp.Name, res.Result, res.Detail, now.Format(time.RFC3339))
			if _, err := l.mgr.Raise(ctx, Alert{
				Level: level, Key: key, Title: "探测失败：" + sp.Name, Detail: detail,
			}); err != nil {
				log.Printf("health: 上报告警失败（%s）: %v", key, err)
			}
		}
	case ResultOK:
		l.mu.Lock()
		l.fails[sp.Name] = 0
		l.mu.Unlock()
		if l.mgr != nil {
			detail := fmt.Sprintf("探测 %s 已恢复 ok：%s（时间 %s）", sp.Name, res.Detail, now.Format(time.RFC3339))
			if _, err := l.mgr.Resolve(ctx, key, "探测恢复："+sp.Name, detail); err != nil {
				log.Printf("health: 关闭告警失败（%s）: %v", key, err)
			}
		}
	case ResultNoSignal:
		// BR-7.12：无信号源不算 ok 也不算 failed，不触发告警，也不清零失败计数（无法确认恢复）。
	}
	return res
}

// Loop 启动每个探测项的独立周期循环，ctx 取消时优雅退出。
func (l *ProbeLoop) Loop(ctx context.Context) {
	var wg sync.WaitGroup
	for _, sp := range l.specs {
		wg.Add(1)
		go func(sp ProbeSpec) {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				res := l.runOne(ctx, sp)
				if l.cfg.OnResult != nil {
					l.cfg.OnResult(res)
				}
				delay := l.nextDelay(sp, res)
				if err := l.cfg.sleep(ctx, delay); err != nil {
					return
				}
			}
		}(sp)
	}
	wg.Wait()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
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
