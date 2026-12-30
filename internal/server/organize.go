// organize.go BR-3 整理与分类：Service 接线（TMDB 检索 + 115 移动 + 规则/阈值/权重配置）。
package server

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/httpclient"
	"pandanexus/internal/organize"
	"pandanexus/internal/transfer"
)

// prepareOrganize 构造整理服务（路由注册前调用，紧跟 prepareWeb 之后）。
// 若 s.organize 已被显式设置（测试覆盖）则不覆盖。
func (s *Server) prepareOrganize() {
	if s.organize != nil {
		return
	}
	apiKey := strings.TrimSpace(s.cfg.TMDB.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	}
	// BR-3.2 出网口径与 BR-4.3 对齐：配了 proxy.url 就经代理访问 TMDB（境内直连 api.themoviedb.org 不可达）；
	// 未配代理时直连（本地开发/镜像站场景）。代理地址非法则回退直连并告警，不阻断整理启动。
	tmdbClient, err := httpclient.New(s.cfg.Proxy.URL, 20*time.Second)
	if err != nil {
		log.Printf("organize: 代理配置非法（proxy.url=%q），TMDB 检索回退直连: %v", s.cfg.Proxy.URL, err)
		tmdbClient = nil
	}
	searcher := organize.NewTMDBSearcher(organize.TMDBSearcherConfig{
		APIKey:       apiKey,
		Lang:         s.cfg.TMDB.Lang,
		FallbackLang: s.cfg.TMDB.FallbackLang,
		BaseURL:      s.cfg.TMDB.BaseURL,
		Client:       tmdbClient,
	})
	// 115 风控冷却检查（与 BR-2 共享 account_cooldown 持久化阶梯 60s/5m/15m/30m）。
	inCooldown := s.p115InCooldown
	// 命中 115 风控特征：升级账号冷却档位，并标记凭据 rate_limited。
	onRateLimit := s.p115OnRateLimit
	oc := s.cfg.Organize
	inboxDir := s.p115InboxDirName()
	// 待整理目录 cid：app_setting（/netdisk 页面选择）优先，config 兜底。
	ckCtx, ckCancel := context.WithTimeout(context.Background(), 2*time.Second)
	inboxCID := s.p115InboxCID(ckCtx)
	libraryCID := s.p115LibraryCID(ckCtx)
	ckCancel()

	// 真实环境走 115 同盘 move；cookie 缺省从凭据库读取，未绑定则报错（不能落到 LocalMover 写本地盘）。
	mover := organize.NewP115Mover(organize.P115MoverConfig{Cookies: func(ctx context.Context) (string, error) {
		if s.cred == nil {
			return "", errors.New("115 未绑定")
		}
		ck, err := s.cred.GetCookie(ctx, "p115")
		if err != nil || strings.TrimSpace(ck) == "" {
			return "", errors.New("115 未绑定")
		}
		return ck, nil
	},
		Pacer:       s.p115Pacer(), // 与 /netdisk 目录浏览 API 共用同一节流器
		InboxDir:    inboxDir,
		InboxCID:    inboxCID,
		LibraryCID:  libraryCID,
		Blocked:     inCooldown,
		OnRateLimit: onRateLimit,
	})

	cfg := organize.Config{
		Root:      s.cfg.Media.Root,
		InboxDir:  inboxDir,
		Threshold: oc.Threshold,
		Blocked:   inCooldown,
		// 115 场景：mover 内路径是云盘相对路径，剥离本地盘前缀（/opt/.../media）。
		// 与 115 mover 选用同口径：115 凭据可用即视为 115 场景（与下方 SetLister 判定一致）。
		MoverAbsPathPrefix: p115MoverAbsPrefix(s.cred, s.cfg.Media.Root),
		OnOrganized:        s.onOrganized,
		StuckThreshold:     time.Duration(oc.StuckThresholdSec) * time.Second,
		Alerter:            s.alertSink(),
	}
	if len(oc.SeriesBindings) > 0 {
		cfg.SeriesBindings = make([]organize.SeriesBinding, 0, len(oc.SeriesBindings))
		for _, b := range oc.SeriesBindings {
			cfg.SeriesBindings = append(cfg.SeriesBindings, organize.SeriesBinding{
				Path: b.Path, TMDBID: b.TMDBID, Title: b.Title, Year: b.Year,
				Season: b.Season, Language: b.Language, Country: b.Country, Genres: append([]string(nil), b.Genres...),
			})
		}
	}
	if oc.Weights != (config.OrganizeWeights{}) {
		cfg.Weights = organize.Weights{
			Exact:        oc.Weights.Exact,
			Contains:     oc.Weights.Contains,
			Other:        oc.Weights.Other,
			YearMatch:    oc.Weights.YearMatch,
			YearMismatch: oc.Weights.YearMismatch,
		}
	}
	if rf := strings.TrimSpace(oc.RulesFile); rf != "" {
		if rs, err := organize.LoadRules(rf); err == nil && len(rs.Rules) > 0 {
			cfg.Rules = rs
		}
	}
	s.organize = organize.NewService(s.st, searcher, mover, cfg)

	// 已绑定 115 凭据时用真实 115 目录列举；否则保持默认 LocalLister（本地开发/演示兜底）。
	if s.cred != nil {
		ckCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ck, err := s.cred.GetCookie(ckCtx, "p115")
		cancel()
		if err == nil && strings.TrimSpace(ck) != "" {
			s.organize.SetLister(organize.NewP115Lister(mover, inboxDir, inboxCID, oc.MaxSubdirDepth))
		}
	}
}

// Organize 返回整理服务（常驻扫描与接口复用）。
func (s *Server) Organize() *organize.Service { return s.organize }

// registerOrganizeRoutes 注册 BR-3 整理相关的 API 与页面（全部需会话）。
func (s *Server) registerOrganizeRoutes() {
	// REST API
	s.mux.HandleFunc("GET /api/v1/organize/overview", s.withAuth(s.handleAPIOrganizeOverview))
	s.mux.HandleFunc("GET /api/v1/organize/tasks", s.withAuth(s.handleAPIOrganizeTasks))
	s.mux.HandleFunc("GET /api/v1/organize/unmatched", s.withAuth(s.handleAPIOrganizeUnmatched))
	s.mux.HandleFunc("POST /api/v1/organize/scan", s.withAuth(s.handleAPIOrganizeScan))
	s.mux.HandleFunc("GET /api/v1/organize/candidates", s.withAuth(s.handleAPIOrganizeCandidates))
	s.mux.HandleFunc("POST /api/v1/organize/rematch", s.withAuth(s.handleAPIOrganizeRematch))
	s.mux.HandleFunc("GET /api/v1/organize/rules", s.withAuth(s.handleAPIOrganizeRulesGet))
	s.mux.HandleFunc("PUT /api/v1/organize/rules", s.withAuth(s.handleAPIOrganizeRulesPut))
	s.mux.HandleFunc("GET /api/v1/organize/categories", s.withAuth(s.handleAPIOrganizeCategories))

	// SSR 页面
	s.mux.HandleFunc("GET /organize", s.withAuth(s.handleOrganizePage))
	s.mux.HandleFunc("POST /organize/scan", s.withAuth(s.handleOrganizeScanPage))
	s.mux.HandleFunc("POST /organize/rematch", s.withAuth(s.handleOrganizeRematchPage))
	s.mux.HandleFunc("POST /organize/rules", s.withAuth(s.handleOrganizeRulesPage))
}

// p115MoverAbsPrefix：115 场景（115 凭据可用）时返回需要从 mover 路径剥离的本地盘前缀
// （media.root，如 /opt/pandanexus/media），使 srcMovePath 传给 P115Mover 的是云盘相对路径
// （待整理/S02/xx）。非 115 场景（未绑定凭据，LocalLister+LocalMover）返回空 = 不剥离。
func p115MoverAbsPrefix(cred *transfer.CredStore, mediaRoot string) string {
	if cred == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ck, err := cred.GetCookie(ctx, "p115")
	if err != nil || strings.TrimSpace(ck) == "" {
		return ""
	}
	return strings.TrimRight(mediaRoot, "/")
}
