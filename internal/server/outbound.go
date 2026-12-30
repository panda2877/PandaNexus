// outbound.go 中枢的出网客户端：按域名分流（境外走代理，墙内直连）。
//
// 定位（BR-4.3 / 不做全局代理）：命中 proxy.routes 的域名经 proxy.url 出网，
// 其余一律直连——115 / 夸克 / Emby / 302 播放链路永远不绕墙外。
package server

import (
	"log"
	"net/http"
	"time"

	"pandanexus/internal/httpclient"
)

// outboundClient 返回按域名分流的出网客户端。
// 代理地址非法时不静默直连：命中代理路由的请求直接失败（宁可报错，
// 也不要「以为走了代理、实际裸奔」）。
func (s *Server) outboundClient(timeout time.Duration) *http.Client {
	c, err := httpclient.Routing(s.cfg.Proxy.URL, s.cfg.Proxy.Routes, timeout)
	if err != nil {
		log.Printf("server: 出网代理配置非法（proxy.url），命中代理路由的请求将失败而非直连: %v", err)
		return httpclient.Denied(err.Error(), s.cfg.Proxy.Routes, timeout)
	}
	return c
}
