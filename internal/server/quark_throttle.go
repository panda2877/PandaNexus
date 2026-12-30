// quark_throttle.go 夸克请求节流/冷却的 server 侧共享组件（BR-R1 风控优先）：
//   - 冷却：复用 account_cooldown 持久化阶梯（账号名 "quark"，与 BR-2 transfer 同一份 60s/5m/15m/30m 档位），
//     冷却中一律不发夸克请求；
//   - 节流：internal/organize.Pacer（读最小间隔 + 抖动），BR-9 配额探测与 BR-7 夸克健康探测共用同一实例，
//     两个入口共享节奏才不会撞车；
//   - 风控告警键 netdisk:quark_rate_limited（与 transfer.rateLimitAlertKey("quark") 完全一致），
//     避免同一账号出现两套告警键互不去重。
package server

import (
	"context"
	"log"
	"strconv"
	"time"

	"pandanexus/internal/organize"
)

const (
	// quarkAccount 是 account_cooldown / 凭据库里的夸克账号名（transfer accountsFor("crosspan") 同值）。
	quarkAccount = "quark"
	// alertKeyRateLimitQuark 是夸克限流告警去重键（与 transfer.rateLimitAlertKey("quark") 同值）。
	alertKeyRateLimitQuark = "netdisk:quark_rate_limited"
)

// quarkInCooldown 返回夸克账号是否处于风控冷却中（读 account_cooldown）。
func (s *Server) quarkInCooldown(ctx context.Context) bool {
	return s.accountInCooldown(ctx, quarkAccount)
}

// quarkOnRateLimit 命中夸克风控特征：升级冷却档位、标凭据 rate_limited、落 warning 告警。
func (s *Server) quarkOnRateLimit(ctx context.Context, rlErr error) {
	next, until, ok := s.bumpAccountCooldown(ctx, quarkAccount)
	if !ok {
		return
	}
	log.Printf("quark: 触发风控（%v），升级冷却第 %d 档至 %s", rlErr, next, until.Format(time.RFC3339))
	s.raiseSilentAlert(ctx, alertKeyRateLimitQuark, "夸克账号触发风控限流",
		"命中夸克风控特征（"+rlErr.Error()+"），冷却第 "+strconv.Itoa(next)+" 档至 "+until.Format(time.RFC3339))
}

// quarkPacer 返回共享的夸克只读请求节流器（懒构造；配额探测与健康探测共用同一实例）。
func (s *Server) quarkPacer() *organize.Pacer {
	s.quarkPacerMu.Lock()
	defer s.quarkPacerMu.Unlock()
	if s.quarkPacerInst == nil {
		s.quarkPacerInst = s.transferPacer()
	}
	return s.quarkPacerInst
}
