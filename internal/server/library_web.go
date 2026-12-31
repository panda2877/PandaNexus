// library_web.go BR-5.6 / BR-5.7 / BR-5.4 的媒体库 SSR 页面（/library）。
package server

import (
	"net/http"
	"strings"

	"pandanexus/internal/store"
)

// libraryView 是 /library 页面的视图数据。
type libraryView struct {
	Err           string
	Query         string
	HasQuery      bool
	Total         int
	CategoryCount int
	ByState       map[string]int
	ByCategory    map[string]int
	Recent        []store.RecentMediaItem
	Results       []libraryItemJSON
	Invalid       []libraryInvalidItemJSON
	Health        store.LinkHealthSummary
	Threshold     float64
	ThresholdPct  float64 // 阈值百分比（配置值是比例，展示时 ×100）
	RatioPct      float64 // 失效比例百分比
	Exceeded      bool
}

// libraryViewFor 构造页面视图（搜索关键词与统计一次算齐）。
func (s *Server) libraryViewFor(r *http.Request) libraryView {
	ctx := r.Context()
	v := libraryView{
		Query:      strings.TrimSpace(r.URL.Query().Get("q")),
		ByState:    map[string]int{},
		ByCategory: map[string]int{},
		Recent:     []store.RecentMediaItem{},
		Results:    []libraryItemJSON{},
		Invalid:    []libraryInvalidItemJSON{},
		Threshold:  s.cfg.Playback.InvalidAlertRatio,
	}
	v.ThresholdPct = v.Threshold * 100
	v.HasQuery = v.Query != ""
	if s.st == nil {
		v.Err = "存储未就绪"
		return v
	}
	if n, err := s.st.CountMediaItemsTotal(ctx); err == nil {
		v.Total = n
	} else {
		v.Err = "读取条目总数失败: " + err.Error()
	}
	if m, err := s.st.CountMediaItemsByState(ctx); err == nil {
		v.ByState = m
	}
	if m, err := s.st.CountMediaItemsByCategory(ctx); err == nil {
		v.ByCategory = m
		v.CategoryCount = len(m)
	}
	if rows, err := s.st.ListRecentMediaItems(ctx, 20); err == nil {
		v.Recent = rows
	}
	if v.HasQuery {
		if rows, err := s.st.SearchMediaItems(ctx, v.Query, 50); err == nil {
			for _, row := range rows {
				v.Results = append(v.Results, s.libraryItemJSON(row))
			}
		} else if v.Err == "" {
			v.Err = "搜索失败: " + err.Error()
		}
	}
	sum, err := s.st.SummarizeStrmLinkHealth(ctx)
	if err != nil {
		if v.Err == "" {
			v.Err = "读取链路健康失败: " + err.Error()
		}
		return v
	}
	v.Health = sum
	v.RatioPct = sum.Ratio * 100
	v.Exceeded = sum.Ratio > v.Threshold
	for _, res := range []string{store.LinkCheckLinkInvalid, store.LinkCheckResourceDeleted} {
		rows, err := s.st.ListStrmLinksByCheckResult(ctx, res, 50)
		if err != nil {
			continue
		}
		for _, row := range rows {
			v.Invalid = append(v.Invalid, libraryInvalidItemJSON{
				ID: row.ID, Title: row.Title, Year: row.Year, Kind: row.Kind, Category: row.Category,
				State: row.State, StrmRelPath: row.StrmRelPath, LinkState: row.CheckResult,
				ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt,
			})
		}
	}
	return v
}

// GET /library
func (s *Server) handleLibraryPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "library", "library", "媒体库", s.libraryViewFor(r))
}
