package linkprovider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/ratelimit"
)

// UAProvider 是「按播放器 UA 取链」的扩展接口（BR-5 方案 1+2）。
//
// M-6 实测：115 直链 f=1 绑定取链时的 UA，回放必须带同一个 UA。
// 因此 302 换链端点要以「当次请求的 UA」取链；续期也要用回写时记录的 UA 重签。
// fileID 对 115 适配器指的是 pickcode（M-2）。
type UAProvider interface {
	FetchWithUA(ctx context.Context, fileID, ua string) (url string, expireAt time.Time, err error)
}

// P115Provider 是 115 的真实取链适配器：pickcode → 直链 + 过期时间。
// 取链请求统一经 ratelimit.Limiter 节流（BR-R1：单并发 + 抖动 + 失败退避）。
type P115Provider struct {
	client    *netdisk.P115
	cookie    func(ctx context.Context) (string, error)
	defaultUA string
	limiter   *ratelimit.Limiter
}

// NewP115Provider 构造 115 取链适配器；cookie 回调返回已绑定的 115 Cookie（从加密存储读）。
// defaultUA 为未指定播放器 UA 时的默认 UA（入库/无 UA 场景用）。
func NewP115Provider(client *netdisk.P115, cookie func(ctx context.Context) (string, error), defaultUA string) *P115Provider {
	if client == nil {
		client = netdisk.NewP115()
	}
	if defaultUA == "" {
		defaultUA = netdisk.DefaultUA
	}
	return &P115Provider{
		client: client, cookie: cookie, defaultUA: defaultUA,
		limiter: ratelimit.New(ratelimit.DefaultConfig()),
	}
}

// SetLimiter 覆盖默认节流器（测试或按配置定制）。传 nil 会恢复默认。
func (p *P115Provider) SetLimiter(l *ratelimit.Limiter) {
	if l == nil {
		l = ratelimit.New(ratelimit.DefaultConfig())
	}
	p.limiter = l
}

// Fetch 用默认 UA 取链（入库/演示场景）。
func (p *P115Provider) Fetch(ctx context.Context, fileID string) (string, time.Time, error) {
	return p.FetchWithUA(ctx, fileID, p.defaultUA)
}

// FetchWithUA 用指定的播放器 UA 取链。
func (p *P115Provider) FetchWithUA(ctx context.Context, pickcode, ua string) (string, time.Time, error) {
	if pickcode == "" {
		return "", time.Time{}, errors.New("linkprovider: 115 pickcode 为空")
	}
	if p.cookie == nil {
		return "", time.Time{}, errors.New("linkprovider: 115 Cookie 读取器为空")
	}
	cookie, err := p.cookie(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("linkprovider: 读取 115 Cookie 失败: %w", err)
	}
	if cookie == "" {
		return "", time.Time{}, &FetchError{Status: 401, Body: "115 cookie not bound"}
	}
	var (
		info *netdisk.DownloadInfo
		err2 error
	)
	lim := p.limiter
	if lim == nil {
		lim = ratelimit.New(ratelimit.DefaultConfig())
		p.limiter = lim
	}
	if err := lim.Do(ctx, func() error {
		info, err2 = p.client.DownloadURLWithUA(ctx, cookie, pickcode, ua)
		return err2
	}); err != nil {
		var apiErr *netdisk.ErrP115API
		if errors.As(err, &apiErr) {
			return "", time.Time{}, &FetchError{Status: p115Status(apiErr.Code), Body: apiErr.Msg}
		}
		// 网络/解析失败：不判失效（归 unknown）。
		return "", time.Time{}, err
	}
	return info.URL, info.ExpireAt, nil
}

// p115Status 把 115 业务错误码映射成 HTTP 语义状态：
// 登录失效/无权限 → 401（link_invalid 分支）；文件不存在/已删除（50015）→ 404（resource_deleted）；
// 其余 → 502（unknown，不轻判失效）。
func p115Status(code int) int {
	switch code {
	case 99, 401, 990001, 50003:
		return 401
	case 50015:
		return 404
	}
	return 502
}
