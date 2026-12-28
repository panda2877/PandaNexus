// organize.go BR-3 整理与分类：Service 接线（TMDB 检索 + 115 移动 + 规则/阈值/权重配置）。
package server

import (
	"context"
	"errors"
	"os"
	"strings"

	"pandanexus/internal/config"
	"pandanexus/internal/organize"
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
	searcher := organize.NewTMDBSearcher(organize.TMDBSearcherConfig{
		APIKey:       apiKey,
		Lang:         s.cfg.TMDB.Lang,
		FallbackLang: s.cfg.TMDB.FallbackLang,
	})
	// 真实环境走 115 同盘 move；cookie 缺省从凭据库读取，未绑定则报错（不能落到 LocalMover 写本地盘）。
	mover := organize.NewP115Mover(organize.P115MoverConfig{
		Cookies: func(ctx context.Context) (string, error) {
			if s.cred == nil {
				return "", errors.New("115 未绑定")
			}
			ck, err := s.cred.GetCookie(ctx, "p115")
			if err != nil || strings.TrimSpace(ck) == "" {
				return "", errors.New("115 未绑定")
			}
			return ck, nil
		},
	})

	oc := s.cfg.Organize
	cfg := organize.Config{
		Root:      s.cfg.Media.Root,
		InboxDir:  oc.InboxDir,
		Threshold: oc.Threshold,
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
