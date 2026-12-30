// library_api.go BR-5.6 / BR-5.7 / BR-5.4 的库视图 REST API（全部经 withAuth）。
//
// 凭据红线：115 直链（strm_link.url）视同凭据，任何响应都不给原文；
// direct 模式只给说明文字，可播地址一律走中枢 302 换链端点。
package server

import (
	"math"
	"net/http"
	"net/url"
	"strings"

	"pandanexus/internal/store"
)

// libraryRecentItemJSON 是「最近新增」的一行。
type libraryRecentItemJSON struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	Kind      string `json:"kind"`
	Category  string `json:"category"`
	State     string `json:"state"`
	CreatedAt string `json:"created_at"`
}

// libraryItemJSON 是搜索结果的一行：条目字段 + 可播地址 + 元数据/链路状态。
type libraryItemJSON struct {
	ID           int64  `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Year         int    `json:"year"`
	TMDBID       int64  `json:"tmdb_id"`
	Category     string `json:"category"`
	State        string `json:"state"`
	StrmRelPath  string `json:"strm_rel_path"`
	CreatedAt    string `json:"created_at"`
	Mode         string `json:"mode"`
	LinkState    string `json:"link_state"`
	MetaState    string `json:"metadata_state"`
	MetaReason   string `json:"metadata_reason,omitempty"`
	PlayableURL  string `json:"playable_url"`
	PlayableNote string `json:"playable_note"`
}

// libraryInvalidItemJSON 是失效条目的一行（不带可播地址：失效了本来就播不了）。
type libraryInvalidItemJSON struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Year        int    `json:"year"`
	Kind        string `json:"kind"`
	Category    string `json:"category"`
	State       string `json:"state"`
	StrmRelPath string `json:"strm_rel_path"`
	LinkState   string `json:"link_state"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// GET /api/v1/library/overview —— 库视图：总数、状态分布、分类分布、最近新增。
func (s *Server) handleAPILibraryOverview(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储未就绪"})
		return
	}
	ctx := r.Context()
	total, err := s.st.CountMediaItemsTotal(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	byState, err := s.st.CountMediaItemsByState(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	byCategory, err := s.st.CountMediaItemsByCategory(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	recent, err := s.st.ListRecentMediaItems(ctx, 20)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]libraryRecentItemJSON, 0, len(recent))
	for _, it := range recent {
		items = append(items, libraryRecentItemJSON{
			ID: it.ID, Title: it.Title, Year: it.Year, Kind: it.Kind,
			Category: it.Category, State: it.State, CreatedAt: it.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":       total,
		"by_state":    byState,
		"by_category": byCategory,
		"recent":      items,
	})
}

// GET /api/v1/library/search?q=xxx&limit=50 —— 按名称搜索条目，给出可播地址与元数据状态。
func (s *Server) handleAPILibrarySearch(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储未就绪"})
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	items := []libraryItemJSON{}
	if query != "" {
		rows, err := s.st.SearchMediaItems(r.Context(), query, parseQueryLimit(r, 50))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		for _, v := range rows {
			items = append(items, s.libraryItemJSON(v))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": query, "items": items})
}

// GET /api/v1/library/health —— 链路健康：四类计数、失效比例、失效条目列表。
func (s *Server) handleAPILibraryHealth(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储未就绪"})
		return
	}
	ctx := r.Context()
	sum, err := s.st.SummarizeStrmLinkHealth(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	limit := parseQueryLimit(r, 50)
	invalid, err := s.st.ListStrmLinksByCheckResult(ctx, store.LinkCheckLinkInvalid, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	deleted, err := s.st.ListStrmLinksByCheckResult(ctx, store.LinkCheckResourceDeleted, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]libraryInvalidItemJSON, 0, len(invalid)+len(deleted))
	for _, v := range append(invalid, deleted...) {
		items = append(items, libraryInvalidItemJSON{
			ID: v.ID, Title: v.Title, Year: v.Year, Kind: v.Kind, Category: v.Category,
			State: v.State, StrmRelPath: v.StrmRelPath, LinkState: v.CheckResult,
			ExpiresAt: v.ExpiresAt, CreatedAt: v.CreatedAt,
		})
	}
	threshold := s.cfg.Playback.InvalidAlertRatio
	writeJSON(w, http.StatusOK, map[string]any{
		"total": sum.Total,
		"counts": map[string]int{
			store.LinkCheckOK:              sum.Counts[store.LinkCheckOK],
			store.LinkCheckLinkInvalid:     sum.Counts[store.LinkCheckLinkInvalid],
			store.LinkCheckResourceDeleted: sum.Counts[store.LinkCheckResourceDeleted],
			store.LinkCheckUnknown:         sum.Counts[store.LinkCheckUnknown],
			"empty":                        sum.Counts[""],
		},
		"invalid_ratio": roundRatio(sum.Ratio),
		"threshold":     threshold,
		"exceeded":      sum.Ratio > threshold,
		"items":         items,
	})
}

// libraryItemJSON 把库视图一行转成 JSON（含可播地址与说明）。
func (s *Server) libraryItemJSON(v store.LibraryItemView) libraryItemJSON {
	playable, note := s.playableFor(v)
	return libraryItemJSON{
		ID: v.ID, Kind: v.Kind, Title: v.Title, Year: v.Year, TMDBID: v.TMDBID,
		Category: v.Category, State: v.State, StrmRelPath: v.StrmRelPath, CreatedAt: v.CreatedAt,
		Mode: v.Mode, LinkState: v.CheckResult, MetaState: v.MetaState, MetaReason: v.MetaReason,
		PlayableURL: playable, PlayableNote: note,
	}
}

// playableFor 给可播地址与说明：
//   - redirect：给中枢 302 换链地址（客户端直连 115，流量不经中枢）；
//   - direct：不给直链原文（视同凭据），只说明「已按播放器 UA 绑定回写」。
func (s *Server) playableFor(v store.LibraryItemView) (string, string) {
	switch v.Mode {
	case store.LinkModeDirect:
		return "", "已回写直链（按播放器 UA 绑定）"
	case store.LinkModeRedirect:
		base := strings.TrimRight(s.cfg.PlayBaseURL(), "/")
		if base == "" || v.Pickcode == "" {
			return "", "未配置换链端点或条目缺 pickcode，暂不可播"
		}
		return base + "/" + url.PathEscape(v.Pickcode), "中枢 302 换链地址（客户端直连 115）"
	default:
		return "", "尚未入库（无链路）"
	}
}

// roundRatio 把比例收敛到 4 位小数（JSON 里不出现长串浮点尾巴）。
func roundRatio(v float64) float64 {
	return math.Round(v*10000) / 10000
}
