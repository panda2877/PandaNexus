package server

import (
	"context"
	"log"
	"sync"
	"time"
)

// SourceProbeRoundResult 记录一轮后台来源探活的结果，便于测试与运行期观测。
type SourceProbeRoundResult struct {
	ProbedEnabled int
	ProbedRevive  int
	AutoDisabled  []string
	AutoRevived   []string
}

type sourceProbeTarget struct {
	name    string
	enabled bool
}

type sourceProbeOne struct {
	name    string
	enabled bool
	status  string
	err     error
}

// SourceProber 对启用中的检索来源做后台低频探活：持续失效自动停用，自动停用的源低频试恢复。
// 手动启停优先：探测期间若用户手动改了启停状态（auto_disabled 标记变化），本轮不覆盖用户选择。
type SourceProber struct {
	s *Server

	mu         sync.Mutex
	lastRevive map[string]time.Time
}

func newSourceProber(s *Server) *SourceProber {
	return &SourceProber{s: s, lastRevive: make(map[string]time.Time)}
}

func (p *SourceProber) thresholds() (after time.Duration, failCount int, reviveEvery time.Duration, keyword string) {
	cfg := p.s.cfg.Search
	afterH := cfg.AutoDisableAfterHours
	if afterH <= 0 {
		afterH = 24
	}
	failCount = cfg.AutoDisableFailCount
	if failCount <= 0 {
		failCount = 20
	}
	revMin := cfg.SourceReviveIntervalSec
	if revMin <= 0 {
		revMin = 7200
	}
	keyword = cfg.SourceProbeKeyword
	if keyword == "" {
		keyword = "1080p"
	}
	return time.Duration(afterH) * time.Hour, failCount, time.Duration(revMin) * time.Second, keyword
}

// RunRound 执行一轮巡检：并发上限 3 探测候选来源，随后按最新库状态执行自动停用/恢复。
func (p *SourceProber) RunRound(ctx context.Context) SourceProbeRoundResult {
	var res SourceProbeRoundResult
	if p.s.st == nil || p.s.agg == nil {
		return res
	}
	if !p.mu.TryLock() {
		return res
	}
	defer p.mu.Unlock()

	afterDur, maxFails, reviveEvery, kw := p.thresholds()
	rows, err := p.s.st.ListSources(ctx)
	if err != nil {
		return res
	}
	now := time.Now()
	var targets []sourceProbeTarget
	for _, r := range rows {
		if !p.s.agg.HasAdapter(r.Name) {
			continue
		}
		switch {
		case r.Enabled:
			targets = append(targets, sourceProbeTarget{name: r.Name, enabled: true})
		case r.AutoDisabled:
			if last, ok := p.lastRevive[r.Name]; ok && now.Sub(last) < reviveEvery {
				continue
			}
			p.lastRevive[r.Name] = now
			targets = append(targets, sourceProbeTarget{name: r.Name, enabled: false})
		}
	}
	if len(targets) == 0 {
		return res
	}

	results := make([]sourceProbeOne, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for i, t := range targets {
		wg.Add(1)
		go func(i int, t sourceProbeTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = sourceProbeOne{name: t.name, enabled: t.enabled, err: ctx.Err()}
				return
			}
			out, err := p.s.agg.ProbeSource(ctx, t.name, kw)
			results[i] = sourceProbeOne{name: t.name, enabled: t.enabled, status: out.Status, err: err}
		}(i, t)
	}
	wg.Wait()

	for _, r := range results {
		if ctx.Err() != nil {
			break
		}
		if r.err != nil {
			continue // 未发出探测（如无适配器/排队取消），不改变启停状态
		}
		if r.enabled {
			res.ProbedEnabled++
			fresh, err := p.s.st.GetSource(ctx, r.name)
			if err != nil || !fresh.Enabled {
				continue
			}
			if fresh.Status != "failed" {
				continue
			}
			tooLong := false
			if fresh.FailedSince != "" {
				if since, perr := time.Parse(time.RFC3339, fresh.FailedSince); perr == nil && time.Since(since) >= afterDur {
					tooLong = true
				}
			}
			if fresh.FailCount >= maxFails || tooLong {
				if err := p.s.agg.AutoDisableSource(ctx, r.name); err == nil {
					res.AutoDisabled = append(res.AutoDisabled, r.name)
					log.Printf("search-probe: 来源 %s 持续失效已自动停用（fail_count=%d, failed_since=%s）", r.name, fresh.FailCount, fresh.FailedSince)
				}
			}
		} else {
			res.ProbedRevive++
			if r.status != "ok" {
				continue
			}
			fresh, err := p.s.st.GetSource(ctx, r.name)
			// 只有仍是「自动停用」状态才自动拉回；若用户手动启停过（标记已被清 0）则不干预。
			if err != nil || fresh.Enabled || !fresh.AutoDisabled {
				continue
			}
			if err := p.s.agg.AutoEnableSource(ctx, r.name); err == nil {
				res.AutoRevived = append(res.AutoRevived, r.name)
				log.Printf("search-probe: 来源 %s 复活探测成功，已自动恢复启用", r.name)
			}
		}
	}
	return res
}

// SourceProbeLoop 是 serve 常驻的来源巡检循环：启动预热 45 秒后按周期执行，ctx 取消时退出。
func (s *Server) SourceProbeLoop(ctx context.Context) {
	if s.st == nil || s.agg == nil {
		return
	}
	intervalSec := s.cfg.Search.SourceProbeIntervalSec
	if intervalSec <= 0 {
		return
	}
	p := newSourceProber(s)
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	run := func() {
		res := p.RunRound(ctx)
		if len(res.AutoDisabled) > 0 || len(res.AutoRevived) > 0 {
			log.Printf("search-probe: 本轮巡检启用源 %d（自动停用 %v）、复活探测 %d（恢复 %v）",
				res.ProbedEnabled, res.AutoDisabled, res.ProbedRevive, res.AutoRevived)
		}
	}
	run()
	ticker := time.NewTicker(time.Duration(intervalSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
