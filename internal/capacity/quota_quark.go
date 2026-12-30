package capacity

import (
	"context"
	"errors"
	"fmt"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/transfer"
)

// QuarkQuota 是夸克配额适配器（实现 QuotaProvider）。
//
// 节流/冷却/风控回调由 serve.go 从 server 侧注入（与 P115Quota 对称，复用共享 Pacer 与
// account_cooldown，账号名 "quark"）：Quota 调用前先查冷却、再等读节流；命中风控则上报
// （升级冷却档位 + 标凭据 rate_limited + netdisk:quark_rate_limited 告警）。
// 未注入回调时退化为只读调用（由容量服务的 quota_ttl 兜底），不影响测试与离线校验。
type QuarkQuota struct {
	Client      *netdisk.Quark
	Cookie      func(ctx context.Context) string
	InCooldown  func(ctx context.Context) bool
	Wait        func(ctx context.Context) error
	OnRateLimit func(ctx context.Context, err error)
}

// Quota 查询夸克空间配额（字节）。未绑定凭据 / 冷却中 / 命中风控 / 解析失败均返回 error。
func (a *QuarkQuota) Quota(ctx context.Context) (int64, int64, error) {
	if a == nil || a.Client == nil {
		return 0, 0, errors.New("capacity: 夸克配额适配器未初始化")
	}
	if a.Cookie == nil {
		return 0, 0, errors.New("capacity: 夸克凭据读取未配置")
	}
	cookie := a.Cookie(ctx)
	if cookie == "" {
		return 0, 0, errors.New("capacity: 未绑定夸克凭据")
	}
	// BR-R1：冷却期内一律不请求（风控优先；冷却由任何链路命中风控后写入 account_cooldown("quark")）。
	if a.InCooldown != nil && a.InCooldown(ctx) {
		return 0, 0, errors.New("capacity: 夸克账号处于风控冷却中，跳过配额查询")
	}
	if a.Wait != nil {
		if err := a.Wait(ctx); err != nil {
			return 0, 0, fmt.Errorf("capacity: 夸克读节流等待失败: %w", err)
		}
	}
	total, used, err := a.Client.Quota(ctx, cookie)
	if err != nil {
		// 风控特征识别复用 transfer.ClassifyError（与转存链路同一套 429/405/418、code 590075/770004、
		// 风控/频繁/操作过快 等关键字口径），避免两处口径漂移。
		if f := transfer.ClassifyError(0, "", err); f != nil && f.Kind == transfer.FailRateLimit && a.OnRateLimit != nil {
			a.OnRateLimit(ctx, err)
		}
		return 0, 0, err
	}
	if total <= 0 {
		return 0, 0, fmt.Errorf("capacity: 夸克返回配额总量非法（%d）", total)
	}
	return total, used, nil
}
