package capacity

import (
	"context"
	"errors"
	"fmt"

	"pandanexus/internal/netdisk"
)

// QuarkQuota 是夸克配额适配器（实现 QuotaProvider）。
//
// 夸克侧目前没有共享节流/冷却设施（见 serve.go 装配注释），因此这里只做 Cookie 读取与调用，
// 查询频率由容量服务的配额 TTL（默认 30 分钟）兜底；读不到记 no_signal + 日志，不触发冷却。
type QuarkQuota struct {
	Client *netdisk.Quark
	Cookie func(ctx context.Context) string
}

// Quota 查询夸克空间配额（字节）。未绑定凭据 / 解析失败返回 error。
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
	total, used, err := a.Client.Quota(ctx, cookie)
	if err != nil {
		return 0, 0, err
	}
	if total <= 0 {
		return 0, 0, fmt.Errorf("capacity: 夸克返回配额总量非法（%d）", total)
	}
	return total, used, nil
}
