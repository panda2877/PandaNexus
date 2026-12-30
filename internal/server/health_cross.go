// health_cross.go BR-7.4 网盘链路（115 / 夸克）内外矛盾交叉验证。
//
// 外部侧：health_units.go 的 p115（Cookie 验活）与 quark（夸克接口探测）最近一次快照。
// 内部侧：网盘链路的权威持久口径（internal/store 既有字段）：
//   - credential.status（ok | rate_limited | auth_invalid；p115 由 server/p115_throttle.go 与 transfer 写入，quark 由 /netdisk/quark/cookie 与 transfer 写入）
//   - account_cooldown（账号风控冷却未过期，BR-2 §6）
//   - 静默故障告警状态（BR-7.5：netdisk:115_rate_limited；整理扫描成功会 Resolve 该告警，因此也代表整理扫描能力）
//
// 矛盾时探测结果 failed（ProbeLoop 按固定去重键 Raise），一致时 ok（Resolve），
// 缺凭据/无快照 no_signal（既不判矛盾也不告警）。
package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// 网盘链路交叉验证告警去重键（固定，与 cross_validate:tmdb_metadata 风格一致）。
const (
	alertKeyCrossValidateNetdisk115 = "cross_validate:netdisk_115"
	alertKeyCrossValidateQuark      = "cross_validate:quark"
)

// netdiskInternalState 是网盘链路内部权威状态快照（交叉验证用）。
type netdiskInternalState struct {
	available bool   // 有内部信号（能读到内部记录）
	ok        bool   // 内部认为链路正常
	detail    string // 内部状态摘要
}

// netdiskRateLimitAlertKey 返回网盘账号限流告警键（与 BR-7.5 transfer.rateLimitAlertKey 对齐）。
func netdiskRateLimitAlertKey(account string) string {
	if account == "p115" || account == "115" {
		return health.AlertKeyRateLimit115
	}
	return "netdisk:" + account + "_rate_limited"
}

// netdiskInternalStateOf 汇总网盘链路内部权威口径：
//  1. credential.status：rate_limited / auth_invalid ⇒ 异常；ok 或未记录（Cookie 来自配置文件）⇒ 正常；
//     未知状态按异常处理，避免误判为正常。
//  2. account_cooldown：冷却未过期 ⇒ 异常。
//  3. 静默故障告警 netdisk:<account>_rate_limited（115 为固定键 netdisk:115_rate_limited）open ⇒ 异常。
func netdiskInternalStateOf(ctx context.Context, st *store.Store, account string) netdiskInternalState {
	if st == nil {
		return netdiskInternalState{}
	}
	var parts []string
	abnormal := false

	credStatus := ""
	if row, err := st.GetCredential(ctx, account); err == nil {
		credStatus = strings.TrimSpace(row.Status)
	}
	switch credStatus {
	case "", "ok":
	case "rate_limited", "auth_invalid":
		abnormal = true
	default:
		abnormal = true
	}
	if credStatus == "" {
		credStatus = "未记录（使用配置文件 Cookie）"
	}
	parts = append(parts, "凭据状态="+credStatus)

	if _, until, err := st.GetAccountCooldown(ctx, account); err == nil && !until.IsZero() && time.Now().Before(until) {
		abnormal = true
		parts = append(parts, "风控冷却至 "+until.UTC().Format(time.RFC3339))
	}

	alertKey := netdiskRateLimitAlertKey(account)
	if a, err := st.GetAlertState(ctx, alertKey); err == nil && a.State == "open" {
		abnormal = true
		parts = append(parts, "限流告警 "+alertKey+" open")
	}

	return netdiskInternalState{available: true, ok: !abnormal, detail: strings.Join(parts, "，")}
}

// judgeCrossValidateResult 按 BR-7.4 把外部探测快照与内部状态判矛盾（纯函数，便于单测/离线断言）。
func judgeCrossValidateResult(external health.ProbeResult, externalAt time.Time, hasExternal bool, internal netdiskInternalState, externalName string) health.ProbeResult {
	if !hasExternal {
		return health.ProbeResult{Result: health.ResultNoSignal, Detail: "尚无 " + externalName + " 外部探测结果"}
	}
	if external.Result == health.ResultNoSignal {
		return health.ProbeResult{Result: health.ResultNoSignal, Detail: externalName + " 外部探测无信号：" + external.Detail}
	}
	if !internal.available {
		return health.ProbeResult{Result: health.ResultNoSignal, Detail: "缺少 " + externalName + " 内部任务状态"}
	}
	externalOK := external.Result == health.ResultOK
	externalDetail := fmt.Sprintf("%s 外部探测 %s（%s，时间 %s）",
		externalName, external.Result, external.Detail, externalAt.UTC().Format(time.RFC3339))
	internalDetail := fmt.Sprintf("%s 内部状态 %s（时间 %s）",
		externalName, internal.detail, time.Now().UTC().Format(time.RFC3339))
	conflict, detail := health.CrossValidate(internal.ok, externalOK, internalDetail, externalDetail)
	if conflict {
		return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
	}
	return health.ProbeResult{Result: health.ResultOK, Detail: "内部任务状态与外部探测一致：" + externalDetail}
}

// crossValidateNetdiskProbe 构造网盘链路交叉验证探测项（外部快照目标名 / 内部账号名 / 展示名）。
func (s *Server) crossValidateNetdiskProbe(target, account, displayName string) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		s.healthMu.Lock()
		snap, ok := s.healthResults[target]
		s.healthMu.Unlock()
		internal := netdiskInternalStateOf(ctx, s.st, account)
		return judgeCrossValidateResult(snap.res, snap.at, ok, internal, displayName)
	}
}

// crossValidateNetdisk115Probe：115 Cookie 外部探测 × 115 内部状态交叉验证。
func (s *Server) crossValidateNetdisk115Probe() health.Prober {
	return s.crossValidateNetdiskProbe("p115", "p115", "115")
}

// crossValidateQuarkProbe：夸克外部探测 × 夸克内部状态交叉验证。
func (s *Server) crossValidateQuarkProbe() health.Prober {
	return s.crossValidateNetdiskProbe("quark", "quark", "夸克")
}

// SeedProbeSnapshot 注入最近一次探测结果快照（离线验证与交叉验证自检用，不落库）。
func (s *Server) SeedProbeSnapshot(target string, res health.ProbeResult) {
	s.healthMu.Lock()
	if s.healthResults == nil {
		s.healthResults = map[string]healthProbeSnapshot{}
	}
	s.healthResults[target] = healthProbeSnapshot{res: res, at: time.Now().UTC()}
	s.healthMu.Unlock()
}

// NetdiskInternalState 返回网盘链路内部权威状态（导出给离线断言复用）。
func NetdiskInternalState(ctx context.Context, st *store.Store, account string) (ok bool, detail string, available bool) {
	stt := netdiskInternalStateOf(ctx, st, account)
	return stt.ok, stt.detail, stt.available
}

// JudgeNetdiskCrossValidate 按 BR-7.4 判内外矛盾（导出给离线断言复用）。
func JudgeNetdiskCrossValidate(external health.ProbeResult, externalAt time.Time, hasExternal bool, internalOK bool, internalDetail string, hasInternal bool, externalName string) health.ProbeResult {
	return judgeCrossValidateResult(external, externalAt, hasExternal,
		netdiskInternalState{available: hasInternal, ok: internalOK, detail: internalDetail}, externalName)
}
