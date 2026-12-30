// p115_throttle.go 115 请求节流/冷却的 server 侧共享组件（organize 整理与 /netdisk 目录浏览 API 共用）：
//   - Pacer：读/写最小间隔 + 抖动（internal/organize.Pacer），两个入口必须共享同一实例，否则各自节流会击穿；
//   - 冷却检查与风控升级：复用 account_cooldown 持久化阶梯（与 BR-2 共享 60s/5m/15m/30m）。
package server

import (
	"context"
	"log"
	"strconv"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/organize"
	"pandanexus/internal/transfer"
)

// accountInCooldown 返回指定账号是否处于风控冷却中（读 account_cooldown；零值 until 表示无冷却记录）。
// 115 / 夸克共用同一张表与同一套档位，进程重启不清零。
func (s *Server) accountInCooldown(ctx context.Context, account string) bool {
	if s.st == nil {
		return false
	}
	_, until, err := s.st.GetAccountCooldown(ctx, account)
	return err == nil && !until.IsZero() && time.Now().Before(until)
}

// bumpAccountCooldown 命中风控时升级账号冷却档位（复用 BR-2 的 60s/5m/15m/30m 阶梯）并标记凭据 rate_limited，
// 返回新档位与到期时间。s.st 为 nil 时返回 ok=false（不落任何状态）。
func (s *Server) bumpAccountCooldown(ctx context.Context, account string) (next int, until time.Time, ok bool) {
	if s.st == nil {
		return 0, time.Time{}, false
	}
	lvl, _, _ := s.st.GetAccountCooldown(ctx, account)
	next = lvl + 1
	if next > len(transfer.RateLimitCooldown) {
		next = len(transfer.RateLimitCooldown)
	}
	until = time.Now().Add(transfer.CooldownFor(next))
	_ = s.st.SetAccountCooldown(ctx, account, next, until)
	if s.cred != nil {
		_ = s.cred.SetStatus(ctx, account, "rate_limited")
	}
	return next, until, true
}

// p115InCooldown 返回 115 账号是否处于风控冷却中（读 account_cooldown）。
func (s *Server) p115InCooldown(ctx context.Context) bool {
	return s.accountInCooldown(ctx, "p115")
}

// p115OnRateLimit 命中 115 风控特征：升级账号冷却档位，并标记凭据 rate_limited。
func (s *Server) p115OnRateLimit(ctx context.Context, rlErr error) {
	next, until, ok := s.bumpAccountCooldown(ctx, "p115")
	if !ok {
		return
	}
	log.Printf("p115: 触发风控（%v），升级冷却第 %d 档至 %s", rlErr, next, until.Format(time.RFC3339))
	// BR-7.5 静默故障：115 限流信号告警（warning；不依赖通知通道启用，仍落 alert_state）。
	s.raiseSilentAlert(ctx, health.AlertKeyRateLimit115, "115 触发风控限流",
		"命中 115 风控特征（"+rlErr.Error()+"），冷却第 "+strconv.Itoa(next)+" 档至 "+until.Format(time.RFC3339))
}

// transferPacer 按 transfer 配置的读/写最小间隔构造节流器（115 / 夸克各自一个实例）。
func (s *Server) transferPacer() *organize.Pacer {
	readGap := time.Duration(s.cfg.Transfer.MinReadGapMS) * time.Millisecond
	if readGap <= 0 {
		readGap = time.Second
	}
	writeGap := time.Duration(s.cfg.Transfer.MinWriteGapMS) * time.Millisecond
	if writeGap <= 0 {
		writeGap = 3 * time.Second
	}
	return organize.NewPacer(organize.PacerConfig{MinReadGap: readGap, MinWriteGap: writeGap})
}

// p115Pacer 返回共享的 115 请求节流器（懒构造；organize mover 与目录浏览 API 共用同一实例）。
func (s *Server) p115Pacer() *organize.Pacer {
	s.p115PacerMu.Lock()
	defer s.p115PacerMu.Unlock()
	if s.p115PacerInst == nil {
		s.p115PacerInst = s.transferPacer()
	}
	return s.p115PacerInst
}
