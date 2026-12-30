// capacity_wire.go 是 BR-9 容量采集（serve.go 装配）需要的极少导出桥接：
// 复用 server 既有的凭据读取（cred 优先、config 兜底）与 115 共享节流/冷却/风控回调，
// 不新建任何节流或冷却状态。纯新增，不改变既有函数签名。
package server

import "context"

// NetdiskCookie 返回指定网盘（"p115" | "quark"）的 Cookie：凭据库优先，config 兜底；都没有返回空串。
func (s *Server) NetdiskCookie(ctx context.Context, kind string) string {
	switch kind {
	case "p115":
		return s.p115Cookie(ctx)
	case "quark":
		return s.quarkCookie(ctx)
	}
	return ""
}

// P115QuotaThrottle 导出 115 只读请求的节流/冷却/风控回调，供 BR-9 配额采集复用同一 Pacer 与 account_cooldown：
//   - inCooldown：读 account_cooldown，冷却中不请求；
//   - wait：共享 Pacer 的读节流（与 organize mover、/netdisk 目录浏览同一实例）；
//   - onRateLimit：命中风控时升级冷却档位并标凭据 rate_limited（与 p115OnRateLimit 完全一致）。
func (s *Server) P115QuotaThrottle() (inCooldown func(context.Context) bool, wait func(context.Context) error, onRateLimit func(context.Context, error)) {
	return s.p115InCooldown, func(ctx context.Context) error { return s.p115Pacer().Wait(ctx, false) }, s.p115OnRateLimit
}

// QuarkQuotaThrottle 导出夸克只读请求的节流/冷却/风控回调，语义与 P115QuotaThrottle 对称：
//   - inCooldown：读 account_cooldown（账号名 "quark"），冷却中不请求；
//   - wait：共享 Pacer 的读节流（与 BR-7 夸克健康探测同一实例）；
//   - onRateLimit：命中风控时升级冷却档位、标凭据 rate_limited、落 netdisk:quark_rate_limited 告警。
func (s *Server) QuarkQuotaThrottle() (inCooldown func(context.Context) bool, wait func(context.Context) error, onRateLimit func(context.Context, error)) {
	return s.quarkInCooldown, func(ctx context.Context) error { return s.quarkPacer().Wait(ctx, false) }, s.quarkOnRateLimit
}
