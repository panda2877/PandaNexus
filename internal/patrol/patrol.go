// Package patrol 实现 BR-5 步骤 5 的低频巡检与 BR-R1 节流：
//
//   - 到期续期：仅对 mode=direct 且已到续期点（expires_at - RenewSkew）的 strm_link 调
//     library.Renew（经节流器，单并发 + 抖动 + 失败退避）；
//   - 样本抽检：每轮只取 last_check_at 最旧的 sample 条做探测（不做全库高频 HEAD），
//     探测结果写 probe_record（/health「最近探测」）、strm_link 检测结果、并随本轮报告落
//     report 表（/reports「报告」页可见）。
//
// 节流语义见 internal/ratelimit；取链本身的节流在 linkprovider.P115Provider。
package patrol

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/health"
	"pandanexus/internal/library"
	"pandanexus/internal/probe"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

// Config 是巡检配置。
type Config struct {
	Sample    int
	Interval  time.Duration
	Limiter   *ratelimit.Limiter
	DefaultUA string
	Now       func() time.Time

	// Alerts 是告警管理器（nil = 用无通知通道的管理器，只落 alert_state 不发通知）。
	// 告警渠道 U-7 未拍板：注入带通道的 manager 才会真的推送出去。
	Alerts *health.Manager
	// InvalidRatioThreshold 是直链失效比例告警阈值（<=0 时用默认 0.01 = 1%，依据见 DefaultInvalidRatioThreshold）。
	InvalidRatioThreshold float64
	// AutoHeal = true 时，抽检判定 link_invalid 后自动调用一次 svc.Refresh 重签恢复（不在 Limiter 锁内执行）。
	AutoHeal bool

	probeFn func(ctx context.Context, rawURL, ua string) probe.LinkResult // 测试注入；nil = 默认探测
	sleep   func(ctx context.Context, d time.Duration) error              // 测试注入；nil = 默认 sleep
}

// 失效比例告警（BR-5.4）。
const (
	// InvalidRatioAlertKey 是失效比例告警的去重键。
	InvalidRatioAlertKey = "library:invalid_ratio"
	// DefaultInvalidRatioThreshold 是失效比例告警的默认阈值（1%）。
	//
	// 2026-12-30 xibei16g 生产库实测复核后维持 0.01（BR-5 待办 #4）：已检测 182 条全 ok、
	// probe_record 305 条全 ok、0 条失效；0/305 的 95% 上界 ≈ 0.98%（rule of three），与 1% 相符。
	// 按 182 条规模：1 条失效 = 0.55%（不告警）、2 条 = 1.10%（告警）。
	// 必须与 config.Default().Playback.InvalidAlertRatio 保持一致（有单测卡住）。
	DefaultInvalidRatioThreshold = 0.01
)

// FromConfig 把 config.Patrol 转成巡检配置（含该轮探测用的节流器）。
func FromConfig(c config.Patrol, defaultUA string) Config {
	cfg := Config{
		Sample:    c.Sample,
		Interval:  time.Duration(c.IntervalSec) * time.Second,
		DefaultUA: defaultUA,
		Limiter: ratelimit.New(ratelimit.Config{
			MinGap:      time.Duration(c.MinGapMS) * time.Millisecond,
			Jitter:      c.Jitter,
			BackoffBase: time.Duration(c.BackoffBaseMS) * time.Millisecond,
			BackoffMax:  time.Duration(c.BackoffMaxMS) * time.Millisecond,
		}),
	}
	if cfg.Sample <= 0 {
		cfg.Sample = 2
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Minute
	}
	return cfg
}

// Patrol 是低频巡检器：到期续期 + 样本抽检 + 落库。
type Patrol struct {
	st  *store.Store
	svc *library.Service
	rep *report.Service
	cfg Config
}

// New 构造巡检器；rep 可为 nil（只落 probe_record，不出报告轮次）。
func New(st *store.Store, svc *library.Service, rep *report.Service, cfg Config) *Patrol {
	if cfg.Sample <= 0 {
		cfg.Sample = 2
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Limiter == nil {
		cfg.Limiter = ratelimit.New(ratelimit.DefaultConfig())
	}
	if cfg.InvalidRatioThreshold <= 0 {
		cfg.InvalidRatioThreshold = DefaultInvalidRatioThreshold
	}
	if cfg.Alerts == nil && st != nil {
		// 告警渠道 U-7 未拍板：默认用无通知通道的管理器——只落 alert_state，不真的发通知。
		cfg.Alerts = health.NewManager(st, nil)
	}
	if cfg.probeFn == nil {
		cfg.probeFn = defaultProbe
	}
	if cfg.sleep == nil {
		cfg.sleep = sleepCtx
	}
	return &Patrol{st: st, svc: svc, rep: rep, cfg: cfg}
}

func (p *Patrol) now() time.Time { return p.cfg.Now().UTC() }

// RunOnce 跑一轮巡检：
//  1. 到期续期（mode=direct 且到续期点）；
//  2. 取 last_check_at 最旧的 sample 条做探测，写 probe_record 与 strm_link 检测结果；
//  3. 把本轮结果写成 report 轮次（/reports 报告页），并落 raw/derived 归档。
//
// 任何单条目失败只记入本轮（OK=false），不中断整轮；只有库错误或报告落盘失败才返回 error。
func (p *Patrol) RunOnce(ctx context.Context) (report.Round, error) {
	startedAt := p.now()
	round := report.Round{
		ID:        "patrol-" + startedAt.Format("20060102T150405"),
		StartedAt: startedAt.Format(time.RFC3339),
	}
	start := time.Now()
	ok := true

	// 1) 到期续期
	links, err := p.st.ListStrmLinks(ctx)
	if err != nil {
		return round, err
	}
	for _, l := range links {
		if l.Mode != library.ModeDirect {
			continue
		}
		var exp time.Time
		if l.ExpiresAt != "" {
			if t, perr := time.Parse(time.RFC3339, l.ExpiresAt); perr == nil {
				exp = t
			}
		}
		if !library.RenewDue(p.svc.RenewPolicy(), exp, startedAt, p.svc.RenewSkew()) {
			continue
		}
		item := report.Item{Target: targetOf(l.Pickcode), Kind: "renew"}
		t0 := time.Now()
		var res library.RenewResult
		var rerr error
		derr := p.cfg.Limiter.Do(ctx, func() error {
			res, rerr = p.svc.Renew(ctx, l.MediaItemID)
			return rerr
		})
		if derr != nil && rerr == nil {
			rerr = derr
		}
		item.ElapsedMS = time.Since(t0).Milliseconds()
		if rerr != nil {
			item.Result = health.ResultFailed
			item.Detail = "续期失败：" + rerr.Error()
			ok = false
		} else {
			item.Result = health.ResultOK
			item.Detail = fmt.Sprintf("续期 action=%s state=%s failure=%s", res.Action, res.State, res.FailureKind)
			if res.Action == library.ActionFailedUnknown || res.FailureKind != "" {
				item.Result = health.ResultFailed
				ok = false
			}
		}
		round.Items = append(round.Items, item)
	}

	// 2) 样本抽检（按 last_check_at 最旧轮转，每轮不超过 sample 条）
	rows, err := p.st.ListLinksForPatrol(ctx, p.cfg.Sample)
	if err != nil {
		return round, err
	}
	for _, row := range rows {
		item, perr := p.probeRow(ctx, round.ID, row)
		if perr != nil {
			return round, perr
		}
		if item.Result != health.ResultOK {
			ok = false
		}
		round.Items = append(round.Items, item)
	}

	// 3) 失效比例可见性（BR-5.4）：比例超阈值落 critical 告警，回落到阈值以下关闭告警。
	p.checkInvalidRatio(ctx)

	round.ElapsedMS = time.Since(start).Milliseconds()
	round.OK = ok
	if p.rep != nil {
		if err := p.rep.AppendRound(ctx, round); err != nil {
			return round, err
		}
	}
	return round, nil
}

// checkInvalidRatio 统计链路失效比例（分母 = 检测过的链路数）：
// 比例超过阈值落 critical 告警，回落到阈值以下关闭同一条告警。
func (p *Patrol) checkInvalidRatio(ctx context.Context) {
	if p.st == nil || p.cfg.Alerts == nil {
		return
	}
	sum, err := p.st.SummarizeStrmLinkHealth(ctx)
	if err != nil {
		log.Printf("patrol: 统计链路失效比例失败: %v", err)
		return
	}
	threshold := p.cfg.InvalidRatioThreshold
	if sum.Ratio > threshold {
		detail := fmt.Sprintf("失效比例 %.2f%% 超过阈值 %.2f%%（已检测 %d 条，失效 %d 条：直链失效 %d、资源删除 %d）",
			sum.Ratio*100, threshold*100, sum.Total, sum.Invalid,
			sum.Counts[store.LinkCheckLinkInvalid], sum.Counts[store.LinkCheckResourceDeleted])
		if _, err := p.cfg.Alerts.Raise(ctx, health.Alert{
			Level:  health.LevelCritical,
			Key:    InvalidRatioAlertKey,
			Title:  "媒体库直链失效比例超阈值",
			Detail: detail,
		}); err != nil {
			log.Printf("patrol: 落失效比例告警失败: %v", err)
		}
		return
	}
	if _, err := p.cfg.Alerts.Resolve(ctx, InvalidRatioAlertKey, "媒体库直链失效比例回落",
		fmt.Sprintf("失效比例 %.2f%% 已回落到阈值 %.2f%% 以下（已检测 %d 条）", sum.Ratio*100, threshold*100, sum.Total)); err != nil {
		log.Printf("patrol: 关闭失效比例告警失败: %v", err)
	}
}

// probeRow 对一条 strm_link 做一次只读探测，并把结果落到 probe_record + strm_link。
func (p *Patrol) probeRow(ctx context.Context, roundID string, row store.LinkPatrolRow) (report.Item, error) {
	ua := row.PlayerUA
	if ua == "" {
		ua = p.cfg.DefaultUA
	}
	item := report.Item{Target: targetOf(row.Pickcode), Kind: "probe"}
	t0 := time.Now()
	var lr probe.LinkResult
	if err := p.cfg.Limiter.Do(ctx, func() error {
		lr = p.cfg.probeFn(ctx, row.URL, ua)
		return nil
	}); err != nil {
		return item, err
	}
	item.ElapsedMS = time.Since(t0).Milliseconds()
	verdict := lr.Verdict()
	item.Detail = verdict
	if lr.Playable() {
		item.Result = health.ResultOK
	} else {
		item.Result = health.ResultFailed
	}

	// 探针结果落库：健康页「最近探测」读的是 probe_record。
	_ = p.st.InsertProbeRecord(ctx, store.ProbeRecord{
		RoundID: roundID, Target: item.Target, Kind: health.KindDeep,
		Result: item.Result, ElapsedMS: item.ElapsedMS, Detail: verdict,
	})
	// 同步 strm_link 最近检测结果（失败类型供失效可见性使用，不改条目状态）。
	if item.Result == health.ResultOK {
		_ = p.st.UpdateStrmLinkCheck(ctx, row.MediaItemID, "ok", "", "")
	} else {
		fk := lr.FailureKind
		if fk == "" {
			fk = "unknown"
		}
		_ = p.st.UpdateStrmLinkCheck(ctx, row.MediaItemID, fk, fk, verdict)
		// 自动闭环：仅对明确 link_invalid（非网络抖动 unknown、非终态删除）自动重签一次。
		if p.cfg.AutoHeal && p.svc != nil && fk == "link_invalid" {
			if res, rerr := p.svc.Refresh(ctx, row.MediaItemID); rerr == nil && res.FailureKind == "" {
				_ = p.st.UpdateStrmLinkCheck(ctx, row.MediaItemID, "ok", "", "")
				item.Result = health.ResultOK
				item.Detail = verdict + " → 自动重签成功，已恢复"
			} else {
				item.Detail = verdict + " → 自动重签未通过（按失败分类标记）"
			}
		}
	}
	return item, nil
}

// Loop 周期执行 RunOnce，直到 ctx 取消。轮间隔带随机抖动（+0~25%）。
func (p *Patrol) Loop(ctx context.Context) {
	first := true
	for {
		jitter := p.cfg.Interval / 4
		if jitter < time.Second {
			jitter = time.Second
		}
		d := p.cfg.Interval + time.Duration(rand.Int63n(int64(jitter)+1))
		if first {
			// 启动后先等一小段（≤ Interval/4），避免与重启同刻打外部接口。
			d = time.Duration(rand.Int63n(int64(jitter) + 1))
			first = false
		}
		if err := p.cfg.sleep(ctx, d); err != nil {
			return
		}
		if _, err := p.RunOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("patrol: 本轮巡检失败: %v", err)
		}
	}
}

func targetOf(pickcode string) string {
	if pickcode == "" {
		return "link/-"
	}
	return "link/" + pickcode
}

func defaultProbe(ctx context.Context, rawURL, ua string) probe.LinkResult {
	opts := probe.DefaultOptions()
	opts.UA = ua
	opts.NoFollow = false // 跟随 302 整条链：换链端点 → 115 CDN
	return probe.ProbeURL(ctx, rawURL, opts)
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
