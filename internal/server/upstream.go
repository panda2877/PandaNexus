// upstream.go 是 BR-1 §8「上游来源变更提示」的接线与展示：
// 定时同步（serve 常驻低频循环）、REST API（列表 + 手动触发）、/sources 页展示区块。
// 只产出提示，不自动改代码；同步失败只记日志/结果，不中断服务。
package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/search"
	"pandanexus/internal/store"
)

const (
	defaultUpstreamLimit    = 50
	maxUpstreamLimit        = 500
	upstreamFeedHTTPTimeout = 20 * time.Second
	upstreamFeedCtxTimeout  = 25 * time.Second
	upstreamManualTimeout   = 60 * time.Second
)

// upstreamSyncResult 是一次同步的结果汇总（JSON 字段对齐现有 API 的 snake_case 风格）。
type upstreamSyncResult struct {
	Feeds  int      `json:"feeds"`
	Added  int      `json:"added"`
	Failed int      `json:"failed"`
	Errors []string `json:"errors"`
}

// upstreamNoticeItem 是上游变更提示的 JSON 表示。
type upstreamNoticeItem struct {
	ID        int64  `json:"id"`
	Repo      string `json:"repo"`
	SHA       string `json:"sha"`
	Kind      string `json:"kind"`
	KindLabel string `json:"kind_label"`
	Plugin    string `json:"plugin"`
	Title     string `json:"title"`
	SeenAt    string `json:"seen_at"`
}

func upstreamKindLabel(kind string) string {
	switch kind {
	case "added":
		return "新增源"
	case "removed":
		return "移除源"
	case "fixed":
		return "修复源"
	default:
		return "其他"
	}
}

func toUpstreamNoticeItem(n store.UpstreamNotice) upstreamNoticeItem {
	return upstreamNoticeItem{
		ID: n.ID, Repo: n.Repo, SHA: n.SHA, Kind: n.Kind, KindLabel: upstreamKindLabel(n.Kind),
		Plugin: n.Plugin, Title: n.Title, SeenAt: n.SeenAt,
	}
}

// upstreamNoticeView 是 SSR 页面的提示行视图。
type upstreamNoticeView struct {
	Repo      string
	SHA       string
	Kind      string
	KindLabel string
	Plugin    string
	Title     string
	SeenAt    string
}

func upstreamNoticeViews(rows []store.UpstreamNotice) []upstreamNoticeView {
	out := make([]upstreamNoticeView, 0, len(rows))
	for _, n := range rows {
		out = append(out, upstreamNoticeView{
			Repo: n.Repo, SHA: n.SHA, Kind: n.Kind, KindLabel: upstreamKindLabel(n.Kind),
			Plugin: n.Plugin, Title: n.Title, SeenAt: n.SeenAt,
		})
	}
	return out
}

// SyncUpstream 同步全部配置的上游订阅源（逐个拉取、幂等落库）。
// 单个源失败只记录到 Failed/Errors，不影响其它源；不返回致命错误（存储不可用时 Failed/Errors 标注）。
func (s *Server) SyncUpstream(ctx context.Context) upstreamSyncResult {
	res := upstreamSyncResult{Errors: []string{}}
	if s.st == nil {
		res.Failed = 1
		res.Errors = append(res.Errors, "存储不可用")
		return res
	}
	client := &http.Client{Timeout: upstreamFeedHTTPTimeout}
	for _, f := range s.cfg.Upstream.Feeds {
		repo := strings.TrimSpace(f.Repo)
		if repo == "" {
			continue
		}
		feedURL := strings.TrimSpace(f.URL)
		if feedURL == "" {
			feedURL = "https://github.com/" + repo + "/commits.atom"
		}
		res.Feeds++
		fctx, cancel := context.WithTimeout(ctx, upstreamFeedCtxTimeout)
		added, _, err := search.SyncUpstreamNotices(fctx, s.st, client, repo, feedURL)
		cancel()
		if err != nil {
			res.Failed++
			res.Errors = append(res.Errors, repo+": "+err.Error())
			continue
		}
		res.Added += added
	}
	s.upstreamMu.Lock()
	s.upstreamLastSync = time.Now()
	if len(res.Errors) > 0 {
		s.upstreamLastErr = strings.Join(res.Errors, "；")
	} else {
		s.upstreamLastErr = ""
	}
	s.upstreamMu.Unlock()
	return res
}

// UpstreamLoop 是 serve 常驻的低频同步循环：启动即同步一次，之后每 IntervalHours 小时一次。
// 在 ctx 取消（优雅退出）时返回；同步失败只记日志，不崩。
func (s *Server) UpstreamLoop(ctx context.Context) {
	interval := time.Duration(s.cfg.Upstream.IntervalHours) * time.Hour
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	run := func(tag string) {
		res := s.SyncUpstream(ctx)
		if res.Failed > 0 {
			log.Printf("serve: 上游来源变更提示同步（%s）完成：%d 个订阅源，新增 %d 条，%d 个失败：%s",
				tag, res.Feeds, res.Added, res.Failed, strings.Join(res.Errors, "；"))
		} else {
			log.Printf("serve: 上游来源变更提示同步（%s）完成：%d 个订阅源，新增 %d 条",
				tag, res.Feeds, res.Added)
		}
	}
	run("启动")
	if ctx.Err() != nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run("定时")
		}
	}
}

// GET /api/v1/upstream/notices?limit=
func (s *Server) handleAPIUpstreamNotices(w http.ResponseWriter, r *http.Request) {
	items := make([]upstreamNoticeItem, 0)
	if s.st != nil {
		rows, err := s.st.ListUpstreamNotices(r.Context(), parseLimit(r, defaultUpstreamLimit, maxUpstreamLimit))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		for _, row := range rows {
			items = append(items, toUpstreamNoticeItem(row))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// POST /api/v1/upstream/sync — 手动触发一次同步（与常驻定时同步同一逻辑）。
func (s *Server) handleAPIUpstreamSync(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储不可用"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), upstreamManualTimeout)
	defer cancel()
	res := s.SyncUpstream(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": res.Failed == 0, "feeds": res.Feeds, "added": res.Added,
		"failed": res.Failed, "errors": res.Errors,
	})
}

// POST /sources/upstream/sync — /sources 页面的「立即同步」按钮。
func (s *Server) handleSourcesUpstreamSync(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), upstreamManualTimeout)
	defer cancel()
	res := s.SyncUpstream(ctx)
	if res.Failed > 0 && res.Added == 0 {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape(
			"同步上游提示失败: "+strings.Join(res.Errors, "；")), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("上游提示同步完成：%d 个订阅源，新增 %d 条", res.Feeds, res.Added)
	if res.Failed > 0 {
		msg += fmt.Sprintf("，%d 个订阅源失败", res.Failed)
	}
	http.Redirect(w, r, "/sources?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}
