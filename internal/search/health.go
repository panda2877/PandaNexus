package search

import (
	"context"
)

// fillSourceHealth 从存储（或内存回退）补齐失败计数与健康状态。
func (a *Aggregator) fillSourceHealth(ctx context.Context, out *SourceOutcome) {
	if out == nil || out.Source == "" {
		return
	}
	if a.st != nil {
		states, err := a.st.ListSourceStates(ctx)
		if err == nil {
			for _, st := range states {
				if st.Name != out.Source {
					continue
				}
				out.FailCount = st.FailCount
				out.EmptyStreak = st.EmptyStreak
				if st.EmptyStreak >= a.cfg.EmptyStreakHint && st.EmptyStreak > 0 {
					out.Hint = "empty_streak"
				}
				if st.Health != "" {
					out.Health = st.Health
				}
				return
			}
		}
	}
	a.mu.Lock()
	fails := a.failStreak[out.Source]
	a.mu.Unlock()
	out.FailCount = fails
	if out.Health == "" {
		out.Health = HealthFromFailCount(fails, a.cfg.FailThreshold)
	}
}

// HealthFromFailCount 根据连续失败次数计算健康状态（BR-1 §4）。
// 0 失败 → ok；1..threshold-1 → degraded；>=threshold → failed。
func HealthFromFailCount(failCount, threshold int) string {
	if threshold <= 0 {
		threshold = DefaultFailThreshold
	}
	switch {
	case failCount <= 0:
		return SourceHealthOK
	case failCount >= threshold:
		return SourceHealthFailed
	default:
		return SourceHealthDegraded
	}
}

// fillEmptyStreak 填充空结果连续计数与提示标记。
func (a *Aggregator) fillEmptyStreak(name string, out *SourceOutcome) {
	if out == nil {
		return
	}
	if out.EmptyStreak > 0 || out.Hint != "" {
		return
	}
	a.mu.Lock()
	n := a.emptyStreak[name]
	a.mu.Unlock()
	if n < 0 {
		n = 0
	}
	out.EmptyStreak = n
	if n >= a.cfg.EmptyStreakHint && n > 0 {
		out.Hint = "empty_streak"
	}
}
