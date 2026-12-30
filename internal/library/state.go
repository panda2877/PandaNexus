// Package library 实现 BR-5 的入库与续期主干（P2：取链假适配器 + 续期两分支 + 状态机）。
//
// 方案依据：docs/tech/br-05-library-playback.md §4 / §7.2
// 本地验证计划：docs/tech/strm-local-validation.md §3
package library

import (
	"fmt"
	"time"

	"pandanexus/internal/strm"
)

// 媒体条目状态（architecture.md §4 状态机）。
const (
	StatePendingIdentify = "待识别"
	StateIdentified      = "已识别"
	StateOrganized       = "已整理"
	StateScraped         = "已刮削"
	StateIndexed         = "已入库"
	StateDegraded        = "降级"
	StateInvalid         = "失效"
)

// 续期动作（Renew / Refresh 返回值）。
const (
	ActionSkipped       = "skipped"        // 本次无需处理（未到续期点 / 定时续期分支关闭）
	ActionUnchanged     = "unchanged"      // 已重取但 URL 未变（幂等跳过 .strm 重写）
	ActionRewritten     = "rewritten"      // URL 变化，已原子覆盖 .strm 并记 renewed_at
	ActionDegraded      = "degraded"       // link_invalid → 已入库 转 降级（保留 .strm）
	ActionInvalidated   = "invalidated"    // resource_deleted → 已入库 转 失效（保留 .strm）
	ActionFailedUnknown = "failed_unknown" // unknown（超时/5xx）：只记录失败种类，不改状态
)

// strm_link.mode：.strm 里到底放了什么（BR-5 方案 1+2）。
//
//	ModeRedirect = 中枢 302 换链地址（<PlayBaseURL>/<pickcode>）——默认，永不过期；
//	ModeDirect   = 已按某个播放器 UA 回写的 115 直链——只有同 UA 能播，会过期，必须续签。
const (
	ModeRedirect = "redirect"
	ModeDirect   = "direct"
)

// 主链状态顺序（只允许逐级单向推进）。
var stateOrder = map[string]int{
	StatePendingIdentify: 0,
	StateIdentified:      1,
	StateOrganized:       2,
	StateScraped:         3,
	StateIndexed:         4,
}

// CanTransition 判断状态机迁移是否允许：
//   - 主链只允许逐级单向推进：待识别 → 已识别 → 已整理 → 已刮削 → 已入库；
//   - 进入 已入库 后只允许转 降级（link_invalid）/ 失效（resource_deleted），不允许回退到中间态；
//   - 降级 / 失效 在本函数里是终态：失效不可恢复；降级只能经 CanRecover（link_invalid 续签成功
//     或 Index 直接重新入库时）回到 已入库，不走本函数的主链规则。
func CanTransition(from, to string) error {
	if from == to {
		return fmt.Errorf("library: 状态未变化 (%s)", from)
	}
	if from == StateIndexed {
		if to == StateDegraded || to == StateInvalid {
			return nil
		}
		return fmt.Errorf("library: 非法状态迁移 %s → %s（已入库后只允许转 降级/失效）", from, to)
	}
	fromIdx, ok := stateOrder[from]
	if !ok {
		return fmt.Errorf("library: 非法状态迁移 %s → %s（%s 为终态或非法状态）", from, to, from)
	}
	toIdx, ok := stateOrder[to]
	if !ok {
		return fmt.Errorf("library: 非法状态迁移 %s → %s", from, to)
	}
	if toIdx != fromIdx+1 {
		return fmt.Errorf("library: 非法状态迁移 %s → %s（主链只允许逐级单向推进）", from, to)
	}
	return nil
}

// CanRecover 判断「恢复类」状态迁移是否允许（BR-5 W-6）：
//   - 只允许 降级 → 已入库，且失败种类必须是 link_invalid（直链失效，续签成功后可恢复）；
//   - 失效（resource_deleted）是终态，不可恢复；unknown 不触发恢复。
//
// 与 CanTransition 分开：本函数不参与主链推进规则，既有调用方语义不变。
func CanRecover(from, to, failureKind string) error {
	if from == to {
		return fmt.Errorf("library: 状态未变化 (%s)", from)
	}
	if from != StateDegraded {
		return fmt.Errorf("library: 非法状态迁移 %s → %s（只有 降级 可恢复）", from, to)
	}
	if to != StateIndexed {
		return fmt.Errorf("library: 非法状态迁移 %s → %s（恢复只允许回到 已入库）", from, to)
	}
	if failureKind != strm.FailureLinkInvalid {
		return fmt.Errorf("library: 非法状态迁移 %s → %s（失败种类 %q 不可恢复，只有 %s 可恢复）",
			from, to, failureKind, strm.FailureLinkInvalid)
	}
	return nil
}

// CanIndex 判断 Index（重新入库）是否允许把条目推进到 已入库（BR-5 §16 #6）：
//   - 已刮削 → 已入库：沿用主链单向推进（CanTransition）；
//   - 已入库：幂等，无需状态迁移（返回 nil）；
//   - 降级：按恢复语义（CanRecover），只有 link_invalid 允许直接重新入库；
//   - 失效（resource_deleted）：终态，直接拒绝、不复活；
//   - 其他状态/非法迁移：沿用 CanTransition 的报错（跳级/回退仍拒绝）。
//
// 本函数只用于 Index 的入库入口判定，不改变 CanTransition / CanRecover 的既有语义。
func CanIndex(from, failureKind string) error {
	switch from {
	case StateIndexed:
		return nil
	case StateDegraded:
		return CanRecover(from, StateIndexed, failureKind)
	case StateInvalid:
		return fmt.Errorf("library: 非法状态迁移 %s → %s（失效为终态，不可重新入库）", from, StateIndexed)
	default:
		return CanTransition(from, StateIndexed)
	}
}

// StateForFailure 把失效类型映射到目标状态：
// link_invalid → 降级；resource_deleted → 失效；unknown 不转状态（返回空串，下轮重试）。
func StateForFailure(failureKind string) string {
	switch failureKind {
	case strm.FailureLinkInvalid:
		return StateDegraded
	case strm.FailureResourceDeleted:
		return StateInvalid
	default:
		return ""
	}
}

// RenewPolicy 续期分支配置（BR-5 §4.2）。M-6 出结论前两分支都保留，靠配置切换，不删任一分支。
// 配置项：library.Config.RenewPolicy / CLI --renew-policy。
type RenewPolicy string

const (
	// RenewExpire（"expire"）：有 expire 的直链 → 定时（到期前 RenewSkew）续期 + 改写 .strm；
	// 无 expire（空）的直链仍走「只在失效时重取」（Refresh）。
	RenewExpire RenewPolicy = "expire"
	// RenewOnInvalid（"on_invalid"）：不做定时续期，只在失效时重取（Refresh），
	// 即使直链带 expire 也不按时间触发。
	RenewOnInvalid RenewPolicy = "on_invalid"
)

// DefaultRenewSkew 是到期前提前多久开始续期的默认值。
const DefaultRenewSkew = 10 * time.Minute

// ParseRenewPolicy 解析续期策略配置，空串默认 expire。
func ParseRenewPolicy(s string) (RenewPolicy, error) {
	switch RenewPolicy(s) {
	case RenewExpire, RenewOnInvalid:
		return RenewPolicy(s), nil
	case "":
		return RenewExpire, nil
	}
	return "", fmt.Errorf("library: 未知续期策略 %q（可选 expire|on_invalid）", s)
}

// RenewDue 判断按当前配置是否需要对给定 expiresAt 做定时续期：
//   - 策略非 expire → false（只在失效时重取）；
//   - expiresAt 为零值（无 expire）→ false（只在失效时重取）；
//   - now 到达 expiresAt - skew → true。
func RenewDue(policy RenewPolicy, expiresAt, now time.Time, skew time.Duration) bool {
	if policy != RenewExpire {
		return false
	}
	if expiresAt.IsZero() {
		return false
	}
	if skew <= 0 {
		skew = DefaultRenewSkew
	}
	return !now.Before(expiresAt.Add(-skew))
}
