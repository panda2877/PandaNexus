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
	searcher := organize.NewTMDBSearcher(organize.TMDBSearcherConfig{
		APIKey:       apiKey,
		Lang:         s.cfg.TMDB.Lang,
		FallbackLang: s.cfg.TMDB.FallbackLang,
	})
	// 115 风控冷却检查（与 BR-2 共享 account_cooldown 持久化阶梯 60s/5m/15m/30m）。
	inCooldown := func(ctx context.Context) bool {
		if s.st == nil {
			return false
		}
		_, until, err := s.st.GetAccountCooldown(ctx, "p115")
		return err == nil && !until.IsZero() && time.Now().Before(until)
	}
	// 命中 115 风控特征：升级账号冷却档位，并标记凭据 rate_limited。
	onRateLimit := func(ctx context.Context, rlErr error) {
		if s.st != nil {
			lvl, _, _ := s.st.GetAccountCooldown(ctx, "p115")
			next := lvl + 1
			if next > len(transfer.RateLimitCooldown) {
				next = len(transfer.RateLimitCooldown)
			}
			until := time.Now().Add(transfer.CooldownFor(next))
			_ = s.st.SetAccountCooldown(ctx, "p115", next, until)
			if s.cred != nil {
				_ = s.cred.SetStatus(ctx, "p115", "rate_limited")
			}
			log.Printf("organize: 115 触发风控（%v），升级冷却第 %d 档至 %s", rlErr, next, until.Format(time.RFC3339))
		}
	}
	readGap := time.Duration(s.cfg.Transfer.MinReadGapMS) * time.Millisecond
	if readGap <= 0 {
		readGap = time.Second
	}
	writeGap := time.Duration(s.cfg.Transfer.MinWriteGapMS) * time.Millisecond
	if writeGap <= 0 {
		writeGap = 3 * time.Second
	}
	oc := s.cfg.Organize
	inboxDir := strings.TrimSpace(oc.InboxDir)
	if inboxDir == "" {
		inboxDir = "待整理"
	}
	inboxCID := strings.TrimSpace(s.cfg.Netdisk.P115OrganizeCID)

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
		MinReadGap:  readGap,
		MinWriteGap: writeGap,
		InboxDir:    inboxDir,
		InboxCID:    inboxCID,
		Blocked:     inCooldown,
		OnRateLimit: onRateLimit,
	})

	cfg := organize.Config{
		Root:        s.cfg.Media.Root,
		InboxDir:    inboxDir,
		Threshold:   oc.Threshold,
		Blocked:     inCooldown,
		OnOrganized: s.onOrganized,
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
			s.organize.SetLister(organize.NewP115Lister(mover, inboxDir, inboxCID))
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
