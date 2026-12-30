package capacity

import (
	"context"
	"errors"
)

// 网盘配额适配器（BR-9.1 / BR-9.2）。
//
// 现状（M-11 未决）：115 / 夸克「配额查询」的真实端点与返回字段尚未经内网/实机实测，
// 仓库内现有客户端（internal/netdisk 的 P115 / Quark）只覆盖登录、列目录、分享、上传等接口，
// 没有任何容量/配额字段依据；internal/server/health_units.go 里的 quarkProbe 也只用
// /1/clouddrive/member 判 HTTP/code 是否可用，未解析容量字段。
//
// 因此这里提供「明确的无信号源适配器」：不发任何 HTTP 请求（启动时也不发写请求），
// 调用 Quota 始终返回错误，由 capacity.Service 记为 no_signal（BR-7.12），
// 绝不伪造 0 或假配额数据（BR-R1 风控优先）。
//
// 后续 M-11 实测完成后的接入约束：
//  1. 115 / 夸克域名必须直连，走 internal/httpclient（不经代理），并与 BR-2 共用
//     transfer 的只读节流（min_read_gap_ms）与 account_cooldown 风控冷却预算；
//  2. 仅在 Service 按 capacity_snapshot.captured_at 判定 TTL（默认 30 分钟）到期后才调用；
//  3. 上报真实的 total/used（字节），读不到继续返回 error 标无信号源，不显示 0。
type p115QuotaProvider struct {
	cookie string
}

// NewP115QuotaProvider 构造 115 配额适配器（M-11 待实测，当前恒返回无信号源错误）。
func NewP115QuotaProvider(cookie string) QuotaProvider {
	return &p115QuotaProvider{cookie: cookie}
}

func (p *p115QuotaProvider) Quota(context.Context) (int64, int64, error) {
	return 0, 0, errors.New("115 配额接口字段待实测（M-11），当前无信号源")
}

type quarkQuotaProvider struct {
	cookie string
}

// NewQuarkQuotaProvider 构造夸克配额适配器（M-11 待实测，当前恒返回无信号源错误）。
func NewQuarkQuotaProvider(cookie string) QuotaProvider {
	return &quarkQuotaProvider{cookie: cookie}
}

func (p *quarkQuotaProvider) Quota(context.Context) (int64, int64, error) {
	return 0, 0, errors.New("夸克配额接口字段待实测（M-11），当前无信号源")
}
