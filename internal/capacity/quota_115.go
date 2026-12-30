package capacity

import (
	"context"
	"errors"
	"fmt"

	"pandanexus/internal/netdisk"
)

// P115Quota 是 115 配额适配器（实现 QuotaProvider）。
//
// 节流/冷却/风控回调由 serve.go 从 server 侧注入（复用共享 Pacer 与 account_cooldown，
// 不另建节流状态）：Quota 调用前先查冷却、再等读节流；命中风控则上报（升级冷却档位）。
type P115Quota struct {
	Client      *netdisk.P115
	Cookie      func(ctx context.Context) string
	InCooldown  func(ctx context.Context) bool
	Wait        func(ctx context.Context) error
	OnRateLimit func(ctx context.Context, err error)
}

// Quota 查询 115 空间配额（字节）。未绑定凭据 / 冷却中 / 命中风控 / 解析失败均返回 error。
func (a *P115Quota) Quota(ctx context.Context) (int64, int64, error) {
	if a == nil || a.Client == nil {
		return 0, 0, errors.New("capacity: 115 配额适配器未初始化")
	}
	if a.Cookie == nil {
		return 0, 0, errors.New("capacity: 115 凭据读取未配置")
	}
	cookie := a.Cookie(ctx)
	if cookie == "" {
		return 0, 0, errors.New("capacity: 未绑定 115 凭据")
	}
	// BR-R1：冷却期内一律不请求（风控优先）。
	if a.InCooldown != nil && a.InCooldown(ctx) {
		return 0, 0, errors.New("capacity: 115 账号处于风控冷却中，跳过配额查询")
	}
	if a.Wait != nil {
		if err := a.Wait(ctx); err != nil {
			return 0, 0, fmt.Errorf("capacity: 115 读节流等待失败: %w", err)
		}
	}
	info, err := a.Client.Space(ctx, cookie)
	if err != nil {
		if errors.Is(err, netdisk.ErrP115RateLimited) && a.OnRateLimit != nil {
			a.OnRateLimit(ctx, err)
		}
		return 0, 0, err
	}
	if info.Total <= 0 {
		return 0, 0, fmt.Errorf("capacity: 115 返回配额总量非法（%d）", info.Total)
	}
	return info.Total, info.Used, nil
}
