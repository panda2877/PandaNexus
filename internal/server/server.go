// Package server 是中枢的 HTTP 入口（SSR + REST API）。
// 方案依据：docs/tech/architecture.md §2/§3（单端口 + 路径分流；SSR 无前端构建链）
package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"pandanexus/internal/auth"
	"pandanexus/internal/config"
	"pandanexus/internal/guard"
	"pandanexus/internal/health"
	"pandanexus/internal/library"
	"pandanexus/internal/metadata"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/onboard"
	"pandanexus/internal/organize"
	"pandanexus/internal/proxy"
	"pandanexus/internal/report"
	"pandanexus/internal/search"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// Server 是中枢 HTTP 服务。
type Server struct {
	cfg     config.Config
	st      *store.Store
	version string
	started time.Time
	mux     *http.ServeMux

	// 简易版前端与认证所需的服务（见 web.go prepareWeb）。
	auth     *auth.Service
	report   *report.Service
	transfer *transfer.Service
	agg      *search.Aggregator
	onboard  onboard.Info
	// BR-3 整理与分类（见 organize.go prepareOrganize）。
	organize *organize.Service
	// BR-4 元数据刮削（见 metadata.go prepareMetadata）；未配置 TMDB API Key 时为 nil。
	metadata *metadata.Service
	// BR-8 不变量守护（见 guard.go prepareGuard）。
	guard *guard.Service
	// BR-7 通知通道（见 notify.go prepareNotifiers）与共享的告警管理器。
	notifiers []health.Notifier
	alerts    *health.Manager
	// BR-7 周期巡检与应用单元视图（见 health_units.go prepareHealth）。
	healthLoop      *health.ProbeLoop
	healthMu        sync.Mutex
	healthResults   map[string]healthProbeSnapshot
	healthUnitSpecs []healthUnitSpec
	// metadataSuspendedFn 可注入内部刮削挂起状态（测试用；nil 时读 s.metadata.Suspended()）。
	metadataSuspendedFn func() bool
	// 302 换链校验与重生成后台批量任务（运行期内存态，串行单任务，防并发打 115）。
	linkJobsMu        sync.Mutex
	linkJobs          map[string]*linkBatchJob
	linkVerifyProbeFn linkProbeFunc
	// BR-7 出网管理（见 proxy.go prepareProxy）：mihomo 控制口 + 目标站探活 + 换节点自愈。
	proxyMgr *proxy.Manager

	// 网盘绑定（BR-2/BR-5）：凭据存储 + 115 扫码客户端 + 待确认二维码。
	cred *transfer.CredStore
	p115 *netdisk.P115
	// library 用于 302 换链端点（BR-5 方案 1+2）；缺凭据时为 nil。
	library   *library.Service
	qrMu      sync.Mutex
	qrPending map[string]pendingQR
	// Emby 入口层直链拦截：emby item id → pickcode 的短缓存（BR-5 §1 方案 1+2 落地）。
	embyMu   sync.Mutex
	embyPick map[string]embyPickEntry
	// embyPrewarmMu 串行住 BR-5.8 入库后预热探测（每条首次 ~3.4s，不并发探 115）。
	embyPrewarmMu sync.Mutex

	// BR-1 来源最近检查时间（内存态，按来源名）。
	sourceMu      sync.Mutex
	sourceChecked map[string]time.Time

	// 115 目录浏览共享节流器（与 organize mover 共用同一实例，见 p115_throttle.go）。
	p115PacerMu   sync.Mutex
	p115PacerInst *organize.Pacer

	// 夸克共享节流器（配额探测 + 健康探测共用同一实例，见 quark_throttle.go）。
	quarkPacerMu   sync.Mutex
	quarkPacerInst *organize.Pacer

	// BR-1 §8 上游来源变更提示同步状态（内存态，展示用）。
	upstreamMu       sync.Mutex
	upstreamLastSync time.Time
	upstreamLastErr  string
}

// New 构造服务并注册路由。
func New(cfg config.Config, st *store.Store, version string) *Server {
	s := &Server{
		cfg: cfg, st: st, version: version, started: time.Now(),
		mux: http.NewServeMux(),
	}
	s.prepareWeb()
	s.prepareNotifiers()
	s.prepareProxy()
	s.prepareMetadata()
	s.prepareOrganize()
	s.prepareGuard()
	s.prepareHealth()

	// 公开（不需会话）：探活、登录/设置/退出、Emby 协议路径（Emby 自认证，BR-10.3）。
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /static/app.css", handleStaticCSS)
	s.mux.HandleFunc("GET /static/app.js", handleStaticJS)
	s.mux.HandleFunc("GET /static/favicon.svg", handleStaticFavicon)
	s.mux.HandleFunc("GET /api/v1/health", s.handleAPIHealth)
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /setup", s.handleSetup)
	s.mux.HandleFunc("POST /logout", s.handleLogout)
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		s.mux.HandleFunc(m+" /emby/", s.handleEmbyProxy)
	}
	// 302 换链端点（BR-5 方案 1+2）：公开，不需要会话——客户端带自己的 UA 来换链。
	s.mux.HandleFunc("GET /play/{pickcode}", s.handlePlayRedirect)

	// 需要会话（BR-10.1/10.2）：页面与 API。
	s.mux.HandleFunc("GET /api/v1/config", s.withAuth(s.handleAPIConfig))
	s.mux.HandleFunc("GET /api/v1/version", s.withAuth(s.handleAPIVersion))
	s.mux.HandleFunc("GET /", s.withAuth(s.handleHomePage))
	s.mux.HandleFunc("GET /search", s.withAuth(s.handleSearchPage))
	s.mux.HandleFunc("POST /search/paste", s.withAuth(s.handleSearchPastePage))
	s.mux.HandleFunc("POST /search/offline", s.withAuth(s.handleSearchOfflineSubmit))
	s.mux.HandleFunc("POST /search/rerun", s.withAuth(s.handleSearchRerunPage))
	s.mux.HandleFunc("GET /sources", s.withAuth(s.handleSourcesPage))
	s.mux.HandleFunc("POST /sources/toggle", s.withAuth(s.handleSourcesTogglePage))
	s.mux.HandleFunc("POST /sources/check", s.withAuth(s.handleSourcesCheckPage))
	s.mux.HandleFunc("POST /sources/upstream/sync", s.withAuth(s.handleSourcesUpstreamSync))
	s.mux.HandleFunc("POST /sources/upstream/adopt", s.withAuth(s.handleSourcesUpstreamAdopt))
	s.mux.HandleFunc("GET /history", s.withAuth(s.handleHistoryPage))

	// BR-1 资源发现 REST API。
	s.mux.HandleFunc("POST /api/v1/search", s.withAuth(s.handleAPISearch))
	s.mux.HandleFunc("GET /api/v1/search/history", s.withAuth(s.handleAPISearchHistory))
	s.mux.HandleFunc("POST /api/v1/search/history/{id}/rerun", s.withAuth(s.handleAPISearchRerun))
	s.mux.HandleFunc("POST /api/v1/search/rerun", s.withAuth(s.handleAPISearchRerunBody))
	s.mux.HandleFunc("POST /api/v1/paste", s.withAuth(s.handleAPIPaste))
	s.mux.HandleFunc("GET /api/v1/sources", s.withAuth(s.handleAPISources))
	s.mux.HandleFunc("POST /api/v1/sources/{name}/enable", s.withAuth(s.handleAPISourceEnable))
	s.mux.HandleFunc("POST /api/v1/sources/{name}/disable", s.withAuth(s.handleAPISourceDisable))
	s.mux.HandleFunc("POST /api/v1/sources/{name}/check", s.withAuth(s.handleAPISourceCheck))
	s.mux.HandleFunc("GET /api/v1/landing-history", s.withAuth(s.handleAPILandingHistory))
	// BR-1 §8 上游来源变更提示（列表 + 手动触发同步 + 采纳）。
	s.mux.HandleFunc("GET /api/v1/upstream/notices", s.withAuth(s.handleAPIUpstreamNotices))
	s.mux.HandleFunc("POST /api/v1/upstream/sync", s.withAuth(s.handleAPIUpstreamSync))
	s.mux.HandleFunc("POST /api/v1/upstream/notices/{id}/adopt", s.withAuth(s.handleAPIUpstreamNoticeAdopt))
	s.mux.HandleFunc("POST /api/v1/upstream/adopt", s.withAuth(s.handleAPIUpstreamAdopt))

	s.mux.HandleFunc("GET /transfers", s.withAuth(s.handleTransfersPage))
	s.mux.HandleFunc("POST /transfers", s.withAuth(s.handleTransferSubmit))
	s.mux.HandleFunc("POST /transfers/retry", s.withAuth(s.handleTransferRetry))
	s.mux.HandleFunc("GET /health", s.withAuth(s.handleHealthPage))
	s.mux.HandleFunc("GET /api/v1/health/units", s.withAuth(s.handleAPIHealthUnits))
	// BR-10.5 暴露面清单：查询与人工维护（upsert）。
	s.mux.HandleFunc("GET /api/v1/exposures", s.withAuth(s.handleAPIExposures))
	s.mux.HandleFunc("POST /api/v1/exposures", s.withAuth(s.handleAPIExposureUpsert))
	// BR-9 容量与配额：独立页面 + REST API。
	s.mux.HandleFunc("GET /capacity", s.withAuth(s.handleCapacityPage))
	s.mux.HandleFunc("GET /api/v1/capacity", s.withAuth(s.handleAPICapacity))
	s.mux.HandleFunc("GET /onboard", s.withAuth(s.handleOnboardPage))
	s.mux.HandleFunc("GET /reports", s.withAuth(s.handleReportsPage))
	s.mux.HandleFunc("GET /reports/export", s.withAuth(s.handleReportExport))
	// BR-11.2/11.3 报告按日/按服务回看与健康摘要导出（REST，需会话；匿名 401）。
	s.mux.HandleFunc("GET /api/v1/reports/day", s.withAuth(s.handleAPIReportDay))
	s.mux.HandleFunc("GET /api/v1/reports/export", s.withAuth(s.handleAPIReportExport))
	// BR-11.4 配置快照：列表 / 创建 / 详情 / 差异对比 + SSR 页面。
	s.mux.HandleFunc("GET /api/v1/snapshots", s.withAuth(s.handleAPISnapshots))
	s.mux.HandleFunc("POST /api/v1/snapshots", s.withAuth(s.handleAPISnapshotCreate))
	s.mux.HandleFunc("GET /api/v1/snapshots/diff", s.withAuth(s.handleAPISnapshotDiff))
	s.mux.HandleFunc("GET /api/v1/snapshots/{id}", s.withAuth(s.handleAPISnapshotGet))
	s.mux.HandleFunc("GET /snapshots", s.withAuth(s.handleSnapshotsPage))
	s.mux.HandleFunc("POST /snapshots", s.withAuth(s.handleSnapshotCreatePage))

	// BR-3 整理与分类：REST API + SSR 页面。
	s.registerOrganizeRoutes()

	// BR-4 元数据刮削：REST API + SSR 页面。
	s.registerMetadataRoutes()

	// BR-5.6 / BR-5.7 / BR-5.4：媒体库视图、条目搜索、失效比例可见。
	s.mux.HandleFunc("GET /library", s.withAuth(s.handleLibraryPage))
	s.mux.HandleFunc("GET /api/v1/library/overview", s.withAuth(s.handleAPILibraryOverview))
	s.mux.HandleFunc("GET /api/v1/library/search", s.withAuth(s.handleAPILibrarySearch))
	s.mux.HandleFunc("GET /api/v1/library/health", s.withAuth(s.handleAPILibraryHealth))
	s.mux.HandleFunc("POST /library/links/verify", s.withAuth(s.handleLibraryVerifyLinksPage))
	s.mux.HandleFunc("POST /library/links/regen", s.withAuth(s.handleLibraryRegenLinksPage))
	s.mux.HandleFunc("GET /api/v1/library/jobs/{id}", s.withAuth(s.handleAPILibraryLinkJob))

	// BR-8 不变量守护：REST API。
	s.registerGuardRoutes()

	// BR-7 通知通道：REST API。
	s.registerNotifyRoutes()

	// BR-7 出网管理：REST API。
	s.registerProxyRoutes()
	s.mux.HandleFunc("GET /proxy", s.withAuth(s.handleProxyPage))
	s.mux.HandleFunc("POST /proxy/probe", s.withAuth(s.handleProxyProbePage))
	s.mux.HandleFunc("POST /proxy/recover", s.withAuth(s.handleProxyRecoverPage))
	s.mux.HandleFunc("POST /proxy/switch", s.withAuth(s.handleProxySwitchPage))
	s.mux.HandleFunc("POST /proxy/refresh", s.withAuth(s.handleProxyRefreshPage))

	// 网盘绑定（BR-2 §2 / BR-5）：115 扫码登录。
	s.mux.HandleFunc("GET /netdisk", s.withAuth(s.handleNetdiskPage))
	s.mux.HandleFunc("POST /netdisk/p115/qr", s.withAuth(s.handleP115QRStart))
	s.mux.HandleFunc("GET /netdisk/p115/qr/status", s.withAuth(s.handleP115QRStatus))
	s.mux.HandleFunc("POST /netdisk/p115/unbind", s.withAuth(s.handleP115Unbind))
	s.mux.HandleFunc("POST /netdisk/p115/check", s.withAuth(s.handleP115Check))
	// 115 目录纳管（LitePan/OpenList 模式）：目录浏览 API（只读）+ /netdisk 页目录选择。
	s.mux.HandleFunc("GET /api/v1/netdisk/p115/dirs", s.withAuth(s.handleAPIOp115Dirs))
	s.mux.HandleFunc("POST /netdisk/p115/dir", s.withAuth(s.handleP115DirPick))
	// 夸克绑定（BR-2 §2：夸克只做中转）。
	s.mux.HandleFunc("POST /netdisk/quark/cookie", s.withAuth(s.handleQuarkCookieBind))
	s.mux.HandleFunc("POST /netdisk/quark/unbind", s.withAuth(s.handleQuarkUnbind))
	return s
}

// Handler 返回 http.Handler（测试用）。
func (s *Server) Handler() http.Handler { return s.mux }

// Library 返回入库/换链服务（巡检调度用）；缺凭据时为 nil。
func (s *Server) Library() *library.Service { return s.library }

// Report 返回报告服务（巡检轮次落库用）。
func (s *Server) Report() *report.Service { return s.report }

// Transfer 返回转存服务（BR-2 常驻 worker 用）。
func (s *Server) Transfer() *transfer.Service { return s.transfer }

// Run 启动 HTTP 服务并优雅关闭。
func (s *Server) Run(ctx context.Context, addr string) error {
	if addr == "" {
		addr = s.cfg.Server.Addr
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           s.mux,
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

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

type healthResponse struct {
	Status        string            `json:"status"`
	Version       string            `json:"version"`
	UptimeSeconds int64             `json:"uptime_seconds"`
	Time          string            `json:"time"`
	DB            string            `json:"db"`
	Checks        map[string]string `json:"checks"`
}

func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	resp := healthResponse{
		Status:        "ok",
		Version:       s.version,
		UptimeSeconds: int64(time.Since(s.started).Seconds()),
		Time:          time.Now().UTC().Format(time.RFC3339),
		DB:            "ok",
		Checks: map[string]string{
			"db":    "ok",
			"media": "configured",
		},
	}
	if s.st != nil {
		if _, err := s.st.CountLibraryIndexTasks(r.Context()); err != nil {
			resp.Status = "degraded"
			resp.DB = "error: " + err.Error()
			resp.Checks["db"] = "error"
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAPIConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Redacted())
}

func (s *Server) handleAPIVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.version})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
