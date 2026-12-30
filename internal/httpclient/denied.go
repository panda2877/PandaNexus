package httpclient

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Denied 返回一个「命中代理路由的请求一律失败」的客户端。
// 用于代理配置非法时的兜底：宁可让境外源报错，也不要静默降级成直连。
// 不命中路由的目标仍然直连（墙内源不受影响）。
func Denied(reason string, routes []string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	suffixes := normalizeRoutes(routes)
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if MatchHost(req.URL.Hostname(), suffixes) {
			return nil, fmt.Errorf("httpclient: %s", reason)
		}
		return nil, nil
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}
