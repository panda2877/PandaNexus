package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// Gateway 是入口层的常驻播放网关（BR-R4 降级路径）。
//
// 拓扑（两个独立进程）：
//
//	客户端 → Gateway(:8080，对外) ─┬→ /emby/*   Emby 反代 + 直链拦截 302
//	                                ├→ /play/{pickcode}  115 换链 302
//	                                └→ 其它      反代到中枢(:8081)
//
// 中枢（pandanexus）停掉时，Gateway 仍独立完成 Emby 反代、拉流拦截与换链，
// 已入库条目照常可播（BR-R4 / BR-A9）；中枢只在「新入库 / 管理页 / API」上不可用。
type Gateway struct {
	cfg   config.Config
	st    *store.Store
	srv   *Server // 复用 /emby 拦截与 /play 换链的实现（library / embyPick / store）
	hub   *url.URL
	proxy *httputil.ReverseProxy
}

// NewGateway 构造入口网关。hubURL 是中枢的内部地址（如 http://127.0.0.1:8081）。
func NewGateway(cfg config.Config, st *store.Store, version, hubURL string) (*Gateway, error) {
	if strings.TrimSpace(hubURL) == "" {
		hubURL = "http://127.0.0.1:8081"
	}
	u, err := url.Parse(hubURL)
	if err != nil {
		return nil, err
	}
	g := &Gateway{cfg: cfg, st: st, hub: u}
	// 复用 Server（只用它的 handleEmbyProxy / handlePlayRedirect / tryEmbyDirectPlay）。
	g.srv = New(cfg, st, version)
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("gateway: 中枢不可达 %s %s: %v", r.Method, r.URL.Path, err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("中枢不可用（入口网关仍在：用播放器连 /emby 仍可播放已入库内容）\n"))
	}
	g.proxy = rp
	return g, nil
}

// Handler 返回网关的 HTTP 处理器。
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	// 302 换链端点：客户端带自己的 UA 来换链，不经中枢。
	mux.HandleFunc("GET /play/{pickcode}", g.srv.handlePlayRedirect)
	// Emby 协议路径：反代 + 直链拦截（入口层不覆盖 Emby 认证，BR-10.3）。
	mux.HandleFunc("/emby", g.srv.handleEmbyProxy)
	mux.HandleFunc("/emby/", g.srv.handleEmbyProxy)
	// 其余（页面、API、静态资源）一律转给中枢。
	mux.HandleFunc("/", g.handleFallback)
	return mux
}

func (g *Gateway) handleFallback(w http.ResponseWriter, r *http.Request) {
	g.sanitizeForwardedHeaders(r)
	g.proxy.ServeHTTP(w, r)
}

// sanitizeForwardedHeaders 在网关反代到中枢前重建转发头（BR-5 待办 #5）。
// 中枢只监听回环，看到的是网关这一跳；若原样透传客户端伪造的
// X-Forwarded-Host/Proto，中枢会因「来源=回环可信代理」而误采信。
//
// 口径：
//   - 入站对端命中 playback.trusted_proxies → 保留可信代理给出的 host/proto/XFF 链；
//   - 否则视为不可信直连 → 用 r.Host + 实际入站协议覆盖 X-Forwarded-Host/Proto，
//     并丢弃客户端自带的 X-Forwarded-For（由 ReverseProxy 追加真实 RemoteAddr）。
func (g *Gateway) sanitizeForwardedHeaders(r *http.Request) {
	if r == nil {
		return
	}
	trusted := trustForwardedHeaders(r, g.cfg.Playback.TrustedProxies)
	host, proto, _ := parseForwardedHost(r, g.cfg.Playback.TrustedProxies)
	if host == "" {
		host = normalizeHost(r.Host)
	}
	if host != "" {
		r.Header.Set("X-Forwarded-Host", host)
	}
	if proto == "" {
		if r.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	r.Header.Set("X-Forwarded-Proto", proto)
	if !trusted {
		r.Header.Del("X-Forwarded-For")
	}
}

// Run 启动网关并优雅关闭。
func (g *Gateway) Run(ctx context.Context, addr string) error {
	if strings.TrimSpace(addr) == "" {
		addr = strings.TrimSpace(g.cfg.Gateway.Addr)
	}
	if strings.TrimSpace(addr) == "" {
		addr = strings.TrimSpace(g.cfg.Server.Addr)
	}
	if strings.TrimSpace(addr) == "" {
		addr = "127.0.0.1:8080"
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           g.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}
