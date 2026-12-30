// Package httpclient 构造带代理与超时的 HTTP 客户端。
//
// BR-4.3：所有刮削请求必须经代理出网——境内直连 TMDB 不可达。
// 代理地址非法时直接报错，不做「静默直连」降级：出网路径必须可控、可观测。
//
// 两种形态：
//   - New：全部请求经同一个代理（TMDB 这类整体境外源）。
//   - Routing：按目标域名分流——命中的走代理，其余直连（搜盘源这类境内外混合的清单）。
package httpclient

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// New 返回一个 HTTP 客户端。
//   - proxyURL 非空时经该代理出网（支持 http / https / socks5 / socks5h）。
//   - proxyURL 为空时直连（仅限本地开发与假适配器测试）。
//   - timeout <= 0 时用 20s。
func New(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// 代理出网时收紧连接超时，避免宿主限流下长时间挂住。
	tr.ResponseHeaderTimeout = timeout
	p := strings.TrimSpace(proxyURL)
	if p != "" {
		u, err := url.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("httpclient: 代理地址非法 %q: %w", p, err)
		}
		if u.Host == "" {
			return nil, fmt.Errorf("httpclient: 代理地址缺少主机 %q", p)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("httpclient: 不支持的代理协议 %q（支持 http/https/socks5）", u.Scheme)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// HasProxy 判断代理地址是否已配置（用于界面展示与探活提示）。
func HasProxy(proxyURL string) bool {
	return strings.TrimSpace(proxyURL) != ""
}

// Routing 返回一个**按域名分流**的 HTTP 客户端：
//   - 目标域名命中 routes（后缀匹配，子域也算）→ 经 proxyURL 出网；
//   - 其余目标 → 直连。
//
// 这是「按需调用代理出口」的落地方式：墙内流量（115 / 夸克 / Emby / 播放）永远直连，
// 只有明确列出的境外域名走代理。proxyURL 为空时整体直连（routes 被忽略）。
// 代理地址非法时返回错误——绝不静默降级成直连。
func Routing(proxyURL string, routes []string, timeout time.Duration) (*http.Client, error) {
	base, err := New(proxyURL, timeout)
	if err != nil {
		return nil, err
	}
	p := strings.TrimSpace(proxyURL)
	if p == "" {
		return base, nil
	}
	u, err := url.Parse(p)
	if err != nil {
		return nil, fmt.Errorf("httpclient: 代理地址非法 %q: %w", p, err)
	}
	suffixes := normalizeRoutes(routes)
	tr := base.Transport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if MatchHost(req.URL.Hostname(), suffixes) {
			return u, nil
		}
		return nil, nil // 直连
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// normalizeRoutes 规整域名后缀规则（小写、去空白、去重）。
func normalizeRoutes(routes []string) []string {
	out := make([]string, 0, len(routes))
	seen := map[string]bool{}
	for _, r := range routes {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out
}

// MatchHost 判断 host 是否命中后缀规则（精确相等或为其子域）。
func MatchHost(host string, suffixes []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, s := range suffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}
