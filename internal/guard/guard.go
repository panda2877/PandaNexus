// Package guard 实现 BR-8 不变量守护：INV-1（禁网盘元数据刮削）、INV-2（禁转码）、
// INV-3（元数据经代理出网）、INV-4（客户端经中枢入口）。每条校验带取值来源留证，
// 读不到标「无信号源」（不判破坏也不判正常），破坏只告警不自动改回。
package guard

import (
	"context"
	"fmt"
	"log"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// 不变量编号。
const (
	INV1 = "INV-1"
	INV2 = "INV-2"
	INV3 = "INV-3"
	INV4 = "INV-4"
)

// 判定取值。
const (
	VerdictOK       = "ok"
	VerdictViolated = "violated"
	VerdictNoSignal = "no_signal"
)

// Signal 是一次字段读取：带取值来源（API、字段路径、取值、读取时间）供 BR-8.5 留证。
type Signal struct {
	API       string
	FieldPath string
	Value     string
	Violated  bool   // 该字段取值是否构成破坏
	Note      string // 破坏原因 / 判定说明（写进 invariant_check.detail）
	Err       error  // 读不到 → 无信号源
}

// Inspector 读取 Emby 侧配置（运行期只读）。
type Inspector interface {
	// ScrapeSignals 返回 INV-1 相关的刮削开关读数（库选项 + 用户权限，两处都读）。
	ScrapeSignals(ctx context.Context) ([]Signal, error)
	// TranscodeSignals 返回 INV-2 相关的转码权限/设置读数。
	TranscodeSignals(ctx context.Context) ([]Signal, error)
	// ServerID 返回指定入口的 Emby ServerId（INV-4）。
	ServerID(ctx context.Context, baseURL string) (Signal, error)
	// ProxyReachable 返回 INV-3：经代理请求 TMDB 是否成功。
	ProxyReachable(ctx context.Context) (Signal, error)
}

// Service 是守护服务。
type Service struct {
	st        *store.Store
	insp      Inspector
	alerter   *health.Manager
	entryBase string // 中枢播放入口
	embyBase  string // Emby 原始实例（:8096）
	now       func() time.Time
	// proxyFails 是经代理探测的连续失败次数（INV-3 抖动保护）。
	proxyFails int
}

// ProxyFailThreshold 是 INV-3 判定为破坏所需的连续失败次数。
// 单次失败只记「无信号源」——代理节点抖动是常态，直接开 critical 告警噪声太大。
const ProxyFailThreshold = 2

// NewService 构造守护服务。
func NewService(st *store.Store, insp Inspector, alerter *health.Manager, entryBase, embyBase string) *Service {
	return &Service{st: st, insp: insp, alerter: alerter, entryBase: entryBase, embyBase: embyBase, now: time.Now}
}

// Report 是一轮校验的汇总。
type Report struct {
	At       string            `json:"at"`
	Verdicts map[string]string `json:"verdicts"` // INV-x → ok | violated | no_signal
	Checks   []store.InvariantCheck
	NewAlert []string // 本轮新触发的告警（去重后）
}

// Loop 周期执行不变量校验（BR-A8：发现时延 ≤5 分钟）。启动即跑一轮，之后按间隔重复。
func (s *Service) Loop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.Check(ctx); err != nil {
			log.Printf("guard: 不变量校验失败: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check 执行一轮不变量校验：写 invariant_check 留证、更新 invariant_state、破坏时 critical 告警。
func (s *Service) Check(ctx context.Context) (Report, error) {
	rep := Report{At: s.now().UTC().Format(time.RFC3339), Verdicts: map[string]string{}}

	collect := func(inv string, sigs []Signal) string {
		verdict := VerdictOK
		for _, sg := range sigs {
			v := VerdictOK
			switch {
			case sg.Err != nil:
				v = VerdictNoSignal
			case sg.Violated:
				v = VerdictViolated
			}
			c := store.InvariantCheck{
				Invariant: inv, API: sg.API, FieldPath: sg.FieldPath,
				Value: sg.Value, Verdict: v, ReadAt: rep.At,
			}
			if sg.Err != nil {
				c.Detail = "无信号源: " + sg.Err.Error()
			} else if sg.Note != "" {
				c.Detail = sg.Note
			}
			_ = s.st.InsertInvariantCheck(ctx, c)
			rep.Checks = append(rep.Checks, c)
			// 任一字段破坏即破坏；否则只要有破坏性读数取 violated；否则若有读数读取失败取 no_signal
			if v == VerdictViolated {
				verdict = VerdictViolated
			} else if v == VerdictNoSignal && verdict == VerdictOK {
				verdict = VerdictNoSignal
			}
		}
		if len(sigs) == 0 {
			verdict = VerdictNoSignal
		}
		// 若既有 violated 又有 no_signal，already violated 优先（上面已处理）。
		rep.Verdicts[inv] = verdict
		return verdict
	}

	if s.insp == nil {
		for _, inv := range []string{INV1, INV2, INV3, INV4} {
			rep.Verdicts[inv] = VerdictNoSignal
		}
		return rep, nil
	}

	if sigs, err := s.insp.ScrapeSignals(ctx); err != nil {
		rep.Verdicts[INV1] = VerdictNoSignal
	} else {
		collect(INV1, sigs)
	}
	if sigs, err := s.insp.TranscodeSignals(ctx); err != nil {
		rep.Verdicts[INV2] = VerdictNoSignal
	} else {
		collect(INV2, sigs)
	}
	if sg, err := s.insp.ProxyReachable(ctx); err != nil {
		sg = Signal{API: "proxy", FieldPath: "tmdb_reachable", Err: err}
		collect(INV3, []Signal{sg})
	} else {
		// INV-3 单次探测失败可能只是节点抖动：连续 ProxyFailThreshold 次失败才判破坏，
		// 否则记为「无信号源」，避免开一条又立刻关掉的 critical 告警。
		if sg.Violated {
			s.proxyFails++
			if s.proxyFails < ProxyFailThreshold {
				sg.Violated = false
				sg.Err = fmt.Errorf("经代理探测失败（连续 %d/%d 次，暂按抖动处理）", s.proxyFails, ProxyFailThreshold)
			}
		} else {
			s.proxyFails = 0
		}
		collect(INV3, []Signal{sg})
	}

	// INV-4：入口与原始实例 ServerId 一致。
	var inv4 []Signal
	entry, err := s.insp.ServerID(ctx, s.entryBase)
	if err != nil {
		inv4 = append(inv4, Signal{API: s.entryBase + " /System/Info/Public", FieldPath: "ServerId", Err: err})
	} else {
		inv4 = append(inv4, entry)
	}
	origin, oerr := s.insp.ServerID(ctx, s.embyBase)
	if oerr != nil {
		inv4 = append(inv4, Signal{API: s.embyBase + " /System/Info/Public", FieldPath: "ServerId", Err: oerr})
	} else {
		inv4 = append(inv4, Signal{API: origin.API, FieldPath: "ServerId", Value: origin.Value})
		if err == nil && origin.Value != entry.Value {
			entry.Violated = true
			inv4 = append(inv4, Signal{
				API: s.entryBase, FieldPath: "ServerId", Value: entry.Value,
				Violated: true,
			})
		}
	}
	collect(INV4, inv4)

	for _, inv := range []string{INV1, INV2, INV3, INV4} {
		v := rep.Verdicts[inv]
		prev, prevSince, _ := s.st.GetInvariantState(ctx, inv)
		if v == VerdictViolated {
			if prev != VerdictViolated {
				_ = s.st.UpsertInvariantState(ctx, inv, VerdictViolated, rep.At)
				if s.alerter != nil {
					raised, _ := s.alerter.Raise(ctx, health.Alert{
						Level:  health.LevelCritical,
						Key:    "invariant:" + inv,
						Title:  "不变量破坏 " + inv,
						Detail: s.detailFor(rep.Checks, inv),
					})
					if raised {
						rep.NewAlert = append(rep.NewAlert, inv)
					}
				}
			}
		} else if v == VerdictOK {
			// 恢复：只要本轮判定为 ok 就尝试关闭告警——
			// 不能要求 prev 恰好是 violated（状态可能被别处改写，那样告警会永远挂着）。
			// Manager.Resolve 内部会判断告警是否真的处于 open，无副作用。
			if s.alerter != nil {
				_, _ = s.alerter.Resolve(ctx, "invariant:"+inv, "不变量恢复 "+inv, "校验通过，取值来源见报告")
			}
			// 保留首次发生时间（判定 ok 时不要用本轮时间覆盖 first_seen_at）。
			firstSeen := prevSince
			if firstSeen == "" {
				firstSeen = rep.At
			}
			_ = s.st.UpsertInvariantState(ctx, inv, VerdictOK, firstSeen)
		} else {
			_ = s.st.UpsertInvariantState(ctx, inv, VerdictNoSignal, prevSince)
		}
	}
	return rep, nil
}

func (s *Service) detailFor(checks []store.InvariantCheck, inv string) string {
	out := ""
	for _, c := range checks {
		if c.Invariant != inv {
			continue
		}
		if c.Verdict == VerdictViolated {
			out += fmt.Sprintf("%s @%s = %q", c.API, c.FieldPath, c.Value)
			if c.Detail != "" {
				out += "（" + c.Detail + "）"
			}
			out += "；"
		}
	}
	if out == "" {
		out = "取值来源见不变式页面"
	}
	return out
}

// InitWrite 记录部署/迁移阶段的一次性初始化写入（BR-8.6，审计必留）。
func (s *Service) InitWrite(ctx context.Context, operator, switchName, oldVal, newVal, reason string) error {
	return s.st.InsertEmbySyncAudit(ctx, store.EmbySyncAudit{
		Operator: operator, SwitchName: switchName, OldValue: oldVal, NewValue: newVal, Reason: reason,
	})
}

// LatestChecks 返回某不变量的最近校验记录（带取值来源）。
func (s *Service) LatestChecks(ctx context.Context, inv string) ([]store.InvariantCheck, error) {
	return s.st.LatestInvariantChecks(ctx, inv)
}
