// Package httpclient 构造带代理与超时的 HTTP 客户端。
//
// BR-4.3：所有刮削请求必须经代理出网——境内直连 TMDB 不可达。
// 代理地址非法时直接报错，不做「静默直连」降级：出网路径必须可控、可观测。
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
