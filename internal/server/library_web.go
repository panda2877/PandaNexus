// library_web.go BR-5.6 / BR-5.7 / BR-5.4 的媒体库 SSR 页面（/library）。
package server

import (
	"net/http"
	"strings"

	"pandanexus/internal/store"
)

func init() {
	addPage("library", `<h1>媒体库</h1>
<p class="sub">BR-5.6 / BR-5.7：库视图（总数、分类分布、状态分布、最近新增）与按名称搜索，给出可播地址与元数据状态；数据来自 DB，不实时扫盘。</p>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}

<div class="grid" style="margin-top:14px">
  <div class="card"><div class="sub">条目总数</div><div class="big">{{.Total}}</div></div>
  <div class="card"><div class="sub">分类数</div><div class="big">{{.CategoryCount}}</div></div>
  <div class="card"><div class="sub">已检测链路</div><div class="big">{{.Health.Total}}</div><div class="sub">检测过的链路数</div></div>
  <div class="card"><div class="sub">失效比例</div><div class="big">{{printf "%.2f%%" .RatioPct}}</div><div class="sub">阈值 {{printf "%.2f%%" .ThresholdPct}}{{if .Exceeded}} · 已超阈值{{end}}</div></div>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">分类分布</h3>
  {{if .ByCategory}}
  <table><tr><th>分类</th><th>条目数</th></tr>
  {{range $cat, $n := .ByCategory}}<tr><td>{{$cat}}</td><td>{{$n}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">暂无条目。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">状态分布</h3>
  {{if .ByState}}
  <table><tr><th>状态</th><th>条目数</th></tr>
  {{range $st, $n := .ByState}}<tr><td>{{$st}}</td><td>{{$n}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">暂无条目。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">最近新增</h3>
  {{if .Recent}}
  <table><tr><th>ID</th><th>标题</th><th>年份</th><th>类型</th><th>分类</th><th>状态</th><th>入库时间</th></tr>
  {{range .Recent}}<tr>
    <td>{{.ID}}</td>
    <td>{{.Title}}<div class="sub"><code>{{.StrmRelPath}}</code></div></td>
    <td>{{.Year}}</td>
    <td>{{.Kind}}</td>
    <td>{{.Category}}</td>
    <td>{{.State}}</td>
    <td class="sub">{{.CreatedAt}}</td>
  </tr>{{end}}
  </table>
  {{else}}<p class="sub">暂无入库条目。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">搜索</h3>
  <form class="inline" method="get" action="/library">
    <input type="text" name="q" value="{{.Query}}" placeholder="按片名搜索" size="28">
    <button>搜索</button>
  </form>
  {{if .HasQuery}}
  <p class="sub">关键词「{{.Query}}」命中 {{len .Results}} 条。</p>
  {{if .Results}}
  <table><tr><th>ID</th><th>片名</th><th>年份</th><th>状态</th><th>可播地址</th><th>元数据状态</th><th>链路状态</th></tr>
  {{range .Results}}<tr>
    <td>{{.ID}}</td>
    <td>{{.Title}}<div class="sub"><code>{{.StrmRelPath}}</code></div></td>
    <td>{{.Year}}</td>
    <td>{{.State}}</td>
    <td>{{if .PlayableURL}}<code>{{.PlayableURL}}</code>{{else}}<span class="sub">{{.PlayableNote}}</span>{{end}}</td>
    <td>{{if .MetaState}}<span class="{{if eq .MetaState "done"}}ok{{else if eq .MetaState "missing"}}warn{{else}}warn{{end}}">{{.MetaState}}</span> {{.MetaReason}}{{else}}<span class="sub">未刮削</span>{{end}}</td>
    <td>{{if .LinkState}}<span class="{{if eq .LinkState "ok"}}ok{{else}}bad{{end}}">{{.LinkState}}</span>{{else}}<span class="sub">未检测</span>{{end}}</td>
  </tr>{{end}}
  </table>
  {{else}}<p class="sub">没有命中的条目。</p>{{end}}
  {{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">链路健康</h3>
  <table>
    <tr><td>直链有效</td><td>{{index .Health.Counts "ok"}}</td></tr>
    <tr><td>直链失效</td><td>{{index .Health.Counts "link_invalid"}}</td></tr>
    <tr><td>资源删除</td><td>{{index .Health.Counts "resource_deleted"}}</td></tr>
    <tr><td>未知失败</td><td>{{index .Health.Counts "unknown"}}</td></tr>
    <tr><td>尚未检测</td><td>{{index .Health.Counts ""}}</td></tr>
    <tr><td>失效比例</td><td>{{printf "%.2f%%" .RatioPct}}（阈值 {{printf "%.2f%%" .ThresholdPct}}）{{if .Exceeded}}<span class="bad">超阈值</span>{{end}}</td></tr>
  </table>
  {{if .Invalid}}
  <h3 style="margin:12px 0 8px;font-size:15px">失效条目</h3>
  <table><tr><th>ID</th><th>标题</th><th>年份</th><th>分类</th><th>条目状态</th><th>链路状态</th><th>.strm</th></tr>
  {{range .Invalid}}<tr>
    <td>{{.ID}}</td>
    <td>{{.Title}}</td>
    <td>{{.Year}}</td>
    <td>{{.Category}}</td>
    <td>{{.State}}</td>
    <td><span class="bad">{{.LinkState}}</span></td>
    <td class="sub"><code>{{.StrmRelPath}}</code></td>
  </tr>{{end}}
  </table>
  {{else}}<p class="sub">没有失效条目。</p>{{end}}
</div>`)
}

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
