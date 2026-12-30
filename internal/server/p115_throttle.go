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

// p115InCooldown 返回 115 账号是否处于风控冷却中（读 account_cooldown）。
func (s *Server) p115InCooldown(ctx context.Context) bool {
	if s.st == nil {
		return false
	}
	_, until, err := s.st.GetAccountCooldown(ctx, "p115")
	return err == nil && !until.IsZero() && time.Now().Before(until)
}

// p115OnRateLimit 命中 115 风控特征：升级账号冷却档位，并标记凭据 rate_limited。
func (s *Server) p115OnRateLimit(ctx context.Context, rlErr error) {
	if s.st == nil {
		return
	}
	lvl, _, _ := s.st.GetAccountCooldown(ctx, "p115")
	next := lvl + 1
	if next > len(transfer.RateLimitCooldown) {
		next = len(transfer.RateLimitCooldown)
	}
	until := time.Now().Add(transfer.CooldownFor(next))
	_ = s.st.SetAccountCooldown(ctx, "p115", next, until)
	if s.cred != nil {
		_ = s.cred.SetStatus(ctx, "p115", "rate_limited")
	}
	log.Printf("p115: 触发风控（%v），升级冷却第 %d 档至 %s", rlErr, next, until.Format(time.RFC3339))
	// BR-7.5 静默故障：115 限流信号告警（warning；不依赖通知通道启用，仍落 alert_state）。
	s.raiseSilentAlert(ctx, health.AlertKeyRateLimit115, "115 触发风控限流",
		"命中 115 风控特征（"+rlErr.Error()+"），冷却第 "+strconv.Itoa(next)+" 档至 "+until.Format(time.RFC3339))
}

// p115Pacer 返回共享的 115 请求节流器（懒构造；organize mover 与目录浏览 API 共用同一实例）。
func (s *Server) p115Pacer() *organize.Pacer {
	s.p115PacerMu.Lock()
	defer s.p115PacerMu.Unlock()
	if s.p115PacerInst == nil {
		readGap := time.Duration(s.cfg.Transfer.MinReadGapMS) * time.Millisecond
		if readGap <= 0 {
			readGap = time.Second
		}
		writeGap := time.Duration(s.cfg.Transfer.MinWriteGapMS) * time.Millisecond
		if writeGap <= 0 {
			writeGap = 3 * time.Second
		}
		s.p115PacerInst = organize.NewPacer(organize.PacerConfig{MinReadGap: readGap, MinWriteGap: writeGap})
	}
	return s.p115PacerInst
}
