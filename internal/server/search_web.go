// search_web.go 是 BR-1 资源发现的 SSR 页面：检索页（升级）、来源状态页、历史页（检索 + 入库）。
package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pandanexus/internal/search"
)

// ---------- 展示辅助 ----------

type typeOption struct {
	Value    string
	Label    string
	Selected bool
}

var searchTypeOptions = []struct{ Value, Label string }{
	{"", "全部类型"},
	{"movie", "电影"},
	{"tv", "电视剧"},
	{"anime", "动漫（番剧）"},
	{"variety", "综艺"},
	{"documentary", "纪录片"},
	{"short", "短剧"},
}

func buildTypeOptions(cur string) []typeOption {
	out := make([]typeOption, 0, len(searchTypeOptions))
	for _, o := range searchTypeOptions {
		out = append(out, typeOption{Value: o.Value, Label: o.Label, Selected: o.Value == cur})
	}
	return out
}

func validSearchType(v string) string {
	for _, o := range searchTypeOptions {
		if o.Value == v && v != "" {
			return v
		}
	}
	return ""
}

func outcomeStatusLabel(status string) string {
	switch status {
	case "ok":
		return "成功"
	case "degraded":
		return "降级"
	case "failed":
		return "失效"
	case "timeout":
		return "超时"
	case "backoff":
		return "退避中"
	case "skipped", "skipped_disabled":
		return "停用"
	default:
		if status == "" {
			return "未知"
		}
		return status
	}
}

func healthLabel(status string) string {
	switch status {
	case "ok", "":
		return "正常"
	case "degraded":
		return "降级"
	case "failed":
		return "已失效"
	case "disabled":
		return "停用"
	default:
		return status
	}
}

func panTypeLabel(pt string) string {
	switch pt {
	case "115":
		return "115"
	case "quark":
		return "夸克"
	case "baidu":
		return "百度"
	case "other":
		return "其他网盘"
	case "magnet":
		return "磁力"
	case "torrent":
		return "种子"
	default:
		if pt == "" {
			return "未知"
		}
		return pt
	}
}

func landingOf(it search.Item) string {
	if it.Landing != "" {
		return it.Landing
	}
	switch it.PanType {
	case "115", "quark":
		return search.LandingTransfer
	case "magnet", "torrent":
		return search.LandingOffline
	default:
		return search.LandingDisplay
	}
}

func landingLabel(landing string) string {
	switch landing {
	case search.LandingTransfer:
		return "可直接落地（转存）"
	case search.LandingOffline:
		return "可直接落地（115 离线）"
	case search.LandingDisplay:
		return "仅展示（不落地）"
	default:
		return landing
	}
}

// ---------- 检索页视图 ----------

type searchItemView struct {
	Source        string
	Title         string
	ShareURL      string
	PanType       string
	PanTypeLabel  string
	Quality       string
	Size          string
	PublishedAt   string
	ExtractCode   string
	InLibrary     bool
	InLibraryNote string
	AlsoInSources string
	Landing       string
	LandingLabel  string
	DisplayOnly   bool
	CanTransfer   bool
	CanOffline    bool
	CanCopy       bool
}

type searchSourceView struct {
	Source        string
	Status        string
	StatusLabel   string
	Health        string
	FailCount     int
	ElapsedMS     int64
	Err           string
	Count         int
	Items         []searchItemView
	Headline      string
	HeadlineClass string
	EmptyText     string
	IsOK          bool
	Cached        bool
}

type pasteResultView struct {
	OK        bool
	Action    string
	PanType   string
	Landing   string
	TaskID    int64
	TaskState string
	Note      string
	Message   string
	Error     string
}

type searchPageView struct {
	Q         string
	Type      string
	Year      string
	TargetDir string
	Types     []typeOption
	Searched  bool
	Cached    bool
	Truncated bool
	ElapsedMS int64
	Sources   []searchSourceView

	Total        int
	OKCount      int
	FailCount    int
	ResultCount  int
	AllDisabled  bool
	AllFailed    bool
	AllOKEmpty   bool
	PartialEmpty bool

	Err      string
	Paste    pasteResultView
	PasteRaw string
}

func pasteViewOf(resp pasteResponse) pasteResultView {
	return pasteResultView{
		OK: resp.OK, Action: resp.Action, PanType: resp.PanType, Landing: resp.Landing,
		TaskID: resp.TaskID, TaskState: resp.TaskState, Note: resp.Note,
		Message: resp.Message, Error: resp.Error,
	}
}

func buildSearchPageView(resp search.Response, q, typ, year, targetDir string) searchPageView {
	v := searchPageView{
		Q: q, Type: typ, Year: year, TargetDir: targetDir,
		Types: buildTypeOptions(typ), Searched: true,
		Cached: resp.Cached, ElapsedMS: resp.ElapsedMS,
	}
	v.Total = len(resp.Sources)

	allSkipped := v.Total > 0
	for _, so := range resp.Sources {
		sv := searchSourceView{
			Source: so.Source, Status: so.Status, StatusLabel: outcomeStatusLabel(so.Status),
			Health: so.Health, FailCount: so.FailCount, ElapsedMS: so.ElapsedMS, Err: so.Err,
			Count: len(so.Items), Cached: resp.Cached,
		}
		isOK := so.Status == "ok"
		sv.IsOK = isOK
		if isOK {
			v.OKCount++
		} else if so.Status == "degraded" || so.Status == "failed" || so.Status == "timeout" || so.Status == "backoff" {
			v.FailCount++
		}
		if so.Status != "skipped" {
			allSkipped = false
		}
		// 组头状态文案（BR-1.5 / 需求 §2.5、§8 B7）。
		switch so.Status {
		case "failed":
			if so.FailCount > 0 {
				sv.Headline = fmt.Sprintf("已失效（连续 %d 次失败），结果缺失", so.FailCount)
			} else {
				sv.Headline = "已失效（结果缺失）"
			}
			sv.HeadlineClass = "bad"
		case "degraded":
			if so.FailCount > 0 {
				sv.Headline = fmt.Sprintf("降级（连续失败 %d 次），结果可能不完整", so.FailCount)
			} else {
				sv.Headline = "降级，结果可能不完整"
			}
			sv.HeadlineClass = "warn"
		case "timeout":
			sv.Headline = "该来源本次超时，结果可能不完整"
			sv.HeadlineClass = "bad"
		case "backoff":
			sv.Headline = "该来源退避中，本次未请求，结果可能不完整"
			sv.HeadlineClass = "warn"
		case "skipped":
			sv.Headline = "已停用"
			sv.HeadlineClass = "sub"
		}
		if isOK {
			sv.EmptyText = "未找到相关资源"
		} else if so.Status == "skipped" {
			sv.EmptyText = "已停用，本次未参与检索"
		} else {
			sv.EmptyText = "不可用，结果不完整"
		}
		for _, it := range so.Items {
			landing := landingOf(it)
			iv := searchItemView{
				Source: it.Source, Title: it.Title, ShareURL: it.ShareURL,
				PanType: it.PanType, PanTypeLabel: panTypeLabel(it.PanType),
				Quality: it.Quality, Size: it.Size, PublishedAt: it.PublishedAt,
				ExtractCode: it.ExtractCode, InLibrary: it.InLibrary, InLibraryNote: it.InLibraryNote,
				AlsoInSources: strings.Join(it.AlsoInSources, "、"),
				Landing:       landing, LandingLabel: landingLabel(landing),
			}
			if iv.Source == "" {
				iv.Source = so.Source
			}
			if iv.Quality == "" {
				iv.Quality = "未知"
			}
			iv.DisplayOnly = landing == search.LandingDisplay
			iv.CanTransfer = landing == search.LandingTransfer && it.ShareURL != ""
			iv.CanOffline = landing == search.LandingOffline && it.ShareURL != ""
			iv.CanCopy = it.ShareURL != ""
			sv.Items = append(sv.Items, iv)
			v.ResultCount++
		}
		v.Sources = append(v.Sources, sv)
	}

	v.AllDisabled = v.Total > 0 && allSkipped
	v.AllFailed = v.Total > 0 && v.OKCount == 0 && v.FailCount > 0
	v.AllOKEmpty = v.Total > 0 && v.OKCount > 0 && v.ResultCount == 0 && v.FailCount == 0
	v.PartialEmpty = v.Total > 0 && v.OKCount > 0 && v.ResultCount == 0 && v.FailCount > 0
	return v
}

func (s *Server) renderSearchPage(w http.ResponseWriter, r *http.Request, v searchPageView) {
	if v.TargetDir == "" {
		v.TargetDir = defaultSearchDir
	}
	if v.Types == nil {
		v.Types = buildTypeOptions(v.Type)
	}
	s.render(w, r, "search", "search", "搜盘", v)
}

// GET /search
func (s *Server) handleSearchPage(w http.ResponseWriter, r *http.Request) {
	rawQ := r.URL.Query().Get("q")
	q, truncated := truncateKeyword(rawQ)
	typ := validSearchType(strings.TrimSpace(r.URL.Query().Get("type")))
	year := strings.TrimSpace(r.URL.Query().Get("year"))
	targetDir := r.URL.Query().Get("target_dir")
	v := searchPageView{
		Q: q, Type: typ, Year: year, TargetDir: targetDir,
		Types: buildTypeOptions(typ), Truncated: truncated,
	}
	if q == "" {
		if rawQ != "" {
			// 纯空白关键词：提示输入。
			v.Err = emptyKeywordMsg
		}
		s.renderSearchPage(w, r, v)
		return
	}
	if s.agg == nil {
		v.Err = "检索服务不可用"
		s.renderSearchPage(w, r, v)
		return
	}
	resp, err := s.agg.SearchQuery(r.Context(), search.Query{Keyword: q, Type: typ, Year: year})
	if err != nil {
		v.Err = err.Error()
		s.renderSearchPage(w, r, v)
		return
	}
	resp = s.enrichResponse(r.Context(), resp)
	for _, so := range resp.Sources {
		if so.Status != "skipped" {
			s.markSourceChecked(so.Source)
		}
	}
	v = buildSearchPageView(resp, q, typ, year, targetDir)
	v.Truncated = truncated
	s.renderSearchPage(w, r, v)
}

// POST /search/paste — 检索页手动粘贴入口：识别结果/拒绝原因/仅展示提示直接回显。
func (s *Server) handleSearchPastePage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	raw := strings.TrimSpace(r.FormValue("raw"))
	resp, _ := s.doPaste(r.Context(), raw)
	v := searchPageView{
		TargetDir: defaultSearchDir,
		Types:     buildTypeOptions(""),
		Paste:     pasteViewOf(resp),
		PasteRaw:  raw,
	}
	s.renderSearchPage(w, r, v)
}

// POST /search/offline — 检索结果「离线到 115」按钮。
func (s *Server) handleSearchOfflineSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	shareURL := strings.TrimSpace(r.FormValue("share_url"))
	title := strings.TrimSpace(r.FormValue("title"))
	if shareURL == "" {
		s.renderSearchPage(w, r, searchPageView{Err: "离线链接不能为空", TargetDir: defaultSearchDir})
		return
	}
	if s.transfer == nil {
		s.renderSearchPage(w, r, searchPageView{Err: "离线到 115 失败: 转存服务不可用", TargetDir: defaultSearchDir})
		return
	}
	if _, _, err := s.transfer.SubmitOffline(r.Context(), shareURL, title, "检索结果", "", nil); err != nil {
		s.renderSearchPage(w, r, searchPageView{
			Err: "离线到 115 失败: " + err.Error(), TargetDir: defaultSearchDir,
		})
		return
	}
	http.Redirect(w, r, "/transfers", http.StatusSeeOther)
}

// ---------- 来源状态页 ----------

type sourcePageRow struct {
	sourceView
	Channels    string
	StatusLabel string
}

type sourcesPageView struct {
	Sources []sourcePageRow
	Msg     string
	MsgBad  bool

	// BR-1 §8 上游来源变更提示（/sources 页展示区块）。
	UpstreamNotices       []upstreamNoticeView
	UpstreamLastSync      string
	UpstreamLastErr       string
	UpstreamFeeds         int
	UpstreamIntervalHours int
}

func (s *Server) sourcesPageData(r *http.Request) sourcesPageView {
	v := sourcesPageView{
		UpstreamFeeds:         len(s.cfg.Upstream.Feeds),
		UpstreamIntervalHours: s.cfg.Upstream.IntervalHours,
	}
	if v.UpstreamIntervalHours <= 0 {
		v.UpstreamIntervalHours = 24
	}
	for _, sv := range s.allSourceViews(r.Context()) {
		v.Sources = append(v.Sources, sourcePageRow{
			sourceView:  sv,
			Channels:    strings.Join(sv.SupportedChannels, " / "),
			StatusLabel: healthLabel(sv.Status),
		})
	}
	if s.st != nil {
		if rows, err := s.st.ListUpstreamNotices(r.Context(), defaultUpstreamLimit); err == nil {
			v.UpstreamNotices = upstreamNoticeViews(rows)
		}
	}
	s.upstreamMu.Lock()
	if !s.upstreamLastSync.IsZero() {
		v.UpstreamLastSync = s.upstreamLastSync.UTC().Format(time.RFC3339)
	}
	v.UpstreamLastErr = s.upstreamLastErr
	s.upstreamMu.Unlock()
	return v
}

// GET /sources
func (s *Server) handleSourcesPage(w http.ResponseWriter, r *http.Request) {
	v := s.sourcesPageData(r)
	v.Msg = r.URL.Query().Get("msg")
	v.MsgBad = r.URL.Query().Get("bad") == "1"
	s.render(w, r, "sources", "sources", "来源状态", v)
}

// POST /sources/toggle — 表单启用/停用来源。
func (s *Server) handleSourcesTogglePage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	enabled := r.FormValue("enabled") == "true" || r.FormValue("action") == "enable"
	if _, err := s.setSourceEnabled(r.Context(), name, enabled); err != nil {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	action := "已停用"
	if enabled {
		action = "已启用"
	}
	http.Redirect(w, r, "/sources?msg="+url.QueryEscape(action+"来源 "+name), http.StatusSeeOther)
}

// POST /sources/check — 表单手动检查单个来源。
func (s *Server) handleSourcesCheckPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	if _, ok := s.findSourceRow(r.Context(), name); !ok {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape("来源不存在: "+name), http.StatusSeeOther)
		return
	}
	if s.agg == nil {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape("检索服务不可用"), http.StatusSeeOther)
		return
	}
	s.markSourceChecked(name)
	outcome, err := s.agg.CheckSource(r.Context(), name)
	if err != nil {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape("检查来源失败: "+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/sources?msg="+url.QueryEscape(fmt.Sprintf(
		"已检查 %s：%s（%d 条，%dms）", name, outcomeStatusLabel(outcome.Status), len(outcome.Items), outcome.ElapsedMS)),
		http.StatusSeeOther)
}

// ---------- 历史页 ----------

type historySearchRow struct {
	ID          int64
	Keyword     string
	Type        string
	Year        string
	StartedAt   string
	ElapsedMS   int64
	HitSources  int
	SourceCount int
	Total       int
	Sources     []sourceHistoryItem
}

type historyLandingRow struct {
	landingHistoryItem
	LandingLabel string
	StateLabel   string
}

type historyPageView struct {
	Searches []historySearchRow
	Landings []historyLandingRow
	Msg      string
}

func landingStateLabel(st string) string {
	switch st {
	case "created", "pending":
		return "已创建"
	case "running", "resolving", "transferring", "verifying":
		return "进行中"
	case "done":
		return "成功"
	case "failed", "auth_invalid", "rate_limited":
		return "失败"
	case "recorded":
		return "仅记录"
	default:
		if st == "" {
			return "—"
		}
		return st
	}
}

// GET /history
func (s *Server) handleHistoryPage(w http.ResponseWriter, r *http.Request) {
	v := historyPageView{}
	if s.st != nil {
		if rows, err := s.st.ListSearchRequests(r.Context(), 100); err == nil {
			for _, row := range rows {
				item := toSearchHistoryItem(row)
				v.Searches = append(v.Searches, historySearchRow{
					ID: row.ID, Keyword: row.Keyword, Type: row.Type, Year: row.Year,
					StartedAt: row.StartedAt, ElapsedMS: row.ElapsedMS,
					HitSources: row.HitSources, SourceCount: row.SourceCount,
					Total: item.Total, Sources: item.Sources,
				})
			}
		}
		if rows, err := s.st.ListLandingRecords(r.Context(), 100); err == nil {
			for _, row := range rows {
				lr := toLandingHistoryItem(row)
				v.Landings = append(v.Landings, historyLandingRow{
					landingHistoryItem: lr,
					LandingLabel:       landingLabel(lr.Landing),
					StateLabel:         landingStateLabel(lr.State),
				})
			}
		}
	}
	if rid := strings.TrimSpace(r.URL.Query().Get("rerun")); rid != "" {
		v.Msg = "已重跑检索，新增历史记录 #" + rid
	}
	if m := strings.TrimSpace(r.URL.Query().Get("msg")); m != "" && v.Msg == "" {
		v.Msg = m
	}
	s.render(w, r, "history", "history", "历史", v)
}

// POST /search/rerun — 历史页「重跑」按钮（新增历史，不覆盖旧记录）。
func (s *Server) handleSearchRerunPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if id <= 0 {
		http.Redirect(w, r, "/history?msg="+url.QueryEscape("无效的历史记录 ID"), http.StatusSeeOther)
		return
	}
	resp, err := s.rerunSearchByID(r.Context(), id)
	if err != nil {
		http.Redirect(w, r, "/history?msg="+url.QueryEscape("重跑失败: "+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/history?rerun="+strconv.FormatInt(resp.RequestID, 10), http.StatusSeeOther)
}

// 确保 time 包被使用（后续扩展时间筛选）。
var _ = time.Now

// ---------- 模板 ----------

func init() {
	addPage("search", `<h1>搜盘</h1>
<p class="sub">按来源分组显示结果，不做跨来源排序/加权；已入库与可落地标记逐条展示。「仅展示」类资源只提供复制链接。</p>
<div class="card">
<form method="get" action="/search">
  <input type="text" name="q" value="{{.Q}}" placeholder="可输入中文片名或外文原名（如 星际穿越 / Interstellar）" style="width:46%">
  <select name="type">{{range .Types}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
  <input type="text" name="year" value="{{.Year}}" placeholder="年份（可选）" style="width:110px">
  <button>搜索</button>
</form>
<p class="sub" style="margin:8px 0 0">检索范围：当前已启用的全部来源；要排除某个来源请到 <a href="/sources">来源状态</a> 停用。</p>
</div>
{{if .Truncated}}<p class="warn">关键词超过 100 字符，已截断检索。</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}

{{if .Paste.Message}}
<div class="card">
  <h3 style="margin:0 0 6px;font-size:15px">手动粘贴结果</h3>
  <p>{{if .Paste.OK}}<span class="ok">已处理</span>{{else}}<span class="bad">已拒绝</span>{{end}}：{{.Paste.Message}}</p>
  {{if .Paste.Note}}<p class="sub">{{.Paste.Note}}</p>{{end}}
  {{if .Paste.PanType}}<p class="sub">识别为：{{.Paste.PanType}} · 落地方式：{{.Paste.Landing}}{{if .Paste.TaskID}} · 任务 #{{.Paste.TaskID}}{{end}}</p>{{end}}
  {{if .Paste.Error}}<p class="err">{{.Paste.Error}}</p>{{end}}
</div>
{{end}}

{{if .Searched}}
  {{if .AllDisabled}}
  <div class="card">
    <p class="warn">当前没有启用的检索来源</p>
    <p class="sub">请前往 <a href="/sources">来源状态页</a> 启用至少一个来源后再检索；也可以直接在下方粘贴分享链接。</p>
  </div>
  {{else if .AllFailed}}
  <div class="card">
    <p class="bad">本次无法完成检索：{{.Total}} 个来源均不可用</p>
    <ul class="sub">{{range .Sources}}<li>{{.Source}}：{{if .Err}}{{.Err}}{{else}}{{.StatusLabel}}{{end}}{{if .FailCount}}（连续失败 {{.FailCount}} 次）{{end}}</li>{{end}}</ul>
    <p class="sub">请前往 <a href="/sources">来源状态页</a> 查看原因或手动检查。</p>
  </div>
  {{else}}
  <div class="card">
    <div class="sub">关键词「{{.Q}}」 · 共 {{.Total}} 个来源，{{.OKCount}} 个成功，{{.FailCount}} 个失败/超时 · 耗时 {{.ElapsedMS}}ms{{if .Cached}} · <span class="warn">缓存</span>{{end}}</div>
    {{if .AllOKEmpty}}
      <p class="warn">已检索 {{.OKCount}} 个来源，未找到与「{{.Q}}」相关的资源</p>
      <p class="sub">下一步：换更短的关键词再试，或直接在下方「手动粘贴链接」提交资源。</p>
    {{end}}
    {{if .PartialEmpty}}
      <p class="warn">部分来源成功但未找到相关资源；部分来源不可用，结果不完整</p>
    {{end}}
  </div>
  {{range .Sources}}
  <div class="card">
    <h3 style="margin:0 0 6px;font-size:15px">{{.Source}} <span class="sub">· {{.StatusLabel}} · {{.Count}} 条 · {{.ElapsedMS}}ms</span>{{if .Cached}} <span class="warn">缓存</span>{{end}}</h3>
    {{if .Headline}}<p class="{{.HeadlineClass}}">{{.Headline}}</p>{{end}}
    {{if .Err}}<p class="sub">原因：{{.Err}}</p>{{end}}
    {{if .Items}}
    <table>
      <tr><th>标题</th><th>类型 / 清晰度</th><th>大小 / 时间</th><th>提取码</th><th>入库</th><th>操作</th></tr>
      {{range .Items}}
      <tr>
        <td>{{.Title}}<div class="sub">来源：{{.Source}} · {{.LandingLabel}}</div>{{if .AlsoInSources}}<div class="sub">其他来源也有：{{.AlsoInSources}}</div>{{end}}</td>
        <td>{{.PanTypeLabel}}<div class="sub">{{.Quality}}</div></td>
        <td class="sub">{{if .Size}}{{.Size}}{{else}}—{{end}}<div>{{if .PublishedAt}}{{.PublishedAt}}{{else}}—{{end}}</div></td>
        <td>{{if .ExtractCode}}<code>{{.ExtractCode}}</code>{{else}}—{{end}}</td>
        <td>{{if .InLibrary}}<span class="ok">已在库</span>{{if .InLibraryNote}}<div class="sub">{{.InLibraryNote}}</div>{{end}}{{else}}未入库{{end}}</td>
        <td>
          {{if .CanTransfer}}<form class="inline" method="post" action="/transfers"><input type="hidden" name="share_url" value="{{.ShareURL}}"><input type="hidden" name="target_dir" value="{{$.TargetDir}}"><button>转存</button></form>{{end}}
          {{if .CanOffline}}<form class="inline" method="post" action="/search/offline"><input type="hidden" name="share_url" value="{{.ShareURL}}"><input type="hidden" name="title" value="{{.Title}}"><button>离线到 115</button></form>{{end}}
          {{if .CanCopy}}<button type="button" onclick="navigator.clipboard.writeText({{.ShareURL}})">复制链接</button>{{end}}
          {{if .DisplayOnly}}<div class="sub">仅展示，不落地</div>{{end}}
        </td>
      </tr>
      {{end}}
    </table>
    {{else}}
    <p class="{{if .IsOK}}sub{{else}}warn{{end}}">{{.EmptyText}}</p>
    {{end}}
  </div>
  {{end}}
  {{end}}
{{end}}

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">手动粘贴链接</h3>
  <p class="sub">支持 115 / 夸克 / 百度分享链接、磁力、.torrent 链接（可带「提取码：xxxx」）。无法识别的文本会被明确拒绝。</p>
  <form method="post" action="/search/paste">
    <p><input type="text" name="raw" value="{{.PasteRaw}}" placeholder="粘贴分享链接、磁力或 .torrent 链接" style="width:70%" required></p>
    <button>识别并提交</button>
  </form>
</div>`)

	addPage("sources", `<h1>来源状态</h1>
<p class="sub">来源清单可插拔：停用后不参与下一次检索但保留在清单中；失效来源显式标记，不自动删除。空结果不判失效，连续失败达到阈值才标「已失效」。</p>
{{if .Msg}}<p class="{{if .MsgBad}}err{{else}}ok{{end}}">{{.Msg}}</p>{{end}}
<div class="card">
{{if .Sources}}
<table>
  <tr><th>来源名</th><th>类型</th><th>支持渠道</th><th>启停</th><th>健康状态</th><th>连续失败</th><th>最近成功</th><th>最近失败原因</th><th>最近检查</th><th>操作</th></tr>
  {{range .Sources}}
  <tr>
    <td>{{.Name}}</td>
    <td>{{.Kind}}</td>
    <td>{{.Channels}}</td>
    <td>{{if .Enabled}}<span class="ok">启用</span>{{else}}<span class="warn">停用</span>{{end}}</td>
    <td>{{if eq .Status "ok"}}<span class="ok">{{.StatusLabel}}</span>{{else if eq .Status "degraded"}}<span class="warn">{{.StatusLabel}}</span>{{else if eq .Status "failed"}}<span class="bad">{{.StatusLabel}}</span>{{else}}<span class="sub">{{.StatusLabel}}</span>{{end}}</td>
    <td>{{.FailCount}}</td>
    <td class="sub">{{if .LastOKAt}}{{.LastOKAt}}{{else}}—{{end}}</td>
    <td>{{if .LastError}}<span class="bad">{{.LastError}}</span>{{else}}—{{end}}</td>
    <td class="sub">{{if .LastCheckedAt}}{{.LastCheckedAt}}{{else}}—{{end}}</td>
    <td>
      {{if .Enabled}}<form class="inline" method="post" action="/sources/toggle"><input type="hidden" name="name" value="{{.Name}}"><input type="hidden" name="enabled" value="false"><button>停用</button></form>{{else}}<form class="inline" method="post" action="/sources/toggle"><input type="hidden" name="name" value="{{.Name}}"><input type="hidden" name="enabled" value="true"><button>启用</button></form>{{end}}
      <form class="inline" method="post" action="/sources/check"><input type="hidden" name="name" value="{{.Name}}"><button>检查</button></form>
    </td>
  </tr>
  {{end}}
</table>
{{else}}<p class="sub">暂无来源配置。请在 config.yaml 的 search.sources 中添加来源后重启。</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">上游来源变更提示</h3>
  <p class="sub">低频订阅上游仓库 commit（默认每 {{.UpstreamIntervalHours}} 小时同步，当前 {{.UpstreamFeeds}} 个订阅源），只产出新增源 / 移除源 / 修复源提示，不自动改代码。{{if .UpstreamLastSync}}上次同步：{{.UpstreamLastSync}}{{end}}{{if .UpstreamLastErr}} · <span class="bad">{{.UpstreamLastErr}}</span>{{end}}</p>
  <form class="inline" method="post" action="/sources/upstream/sync"><button>立即同步</button></form>
  {{if .UpstreamNotices}}
  <table>
    <tr><th>时间</th><th>仓库</th><th>类型</th><th>插件</th><th>标题</th><th>commit</th><th>操作</th></tr>
    {{range .UpstreamNotices}}
    <tr>
      <td class="sub">{{.SeenAt}}</td>
      <td>{{.Repo}}</td>
      <td>{{.KindLabel}}</td>
      <td>{{if .Plugin}}<code>{{.Plugin}}</code>{{else}}—{{end}}</td>
      <td>{{.Title}}</td>
      <td><code>{{.SHA}}</code></td>
      <td>
        {{if .Adopted}}<span class="ok">已采纳</span> {{if .AdoptedName}}<code>{{.AdoptedName}}</code>{{end}}
        {{else}}<form class="inline" method="post" action="/sources/upstream/adopt"><input type="hidden" name="id" value="{{.ID}}"><button>采纳</button></form>{{end}}
      </td>
    </tr>
    {{end}}
  </table>
  {{else}}<p class="sub">暂无上游变更提示。</p>{{end}}
</div>`)

	addPage("history", `<h1>历史</h1>
<p class="sub">检索历史（每次检索一条，可按历史重跑并新增记录）与入库历史（每次落地一条，手动粘贴记为「手动粘贴」）。</p>
{{if .Msg}}<p class="ok">{{.Msg}}</p>{{end}}
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">检索历史</h3>
  {{if .Searches}}
  <table>
    <tr><th>时间</th><th>关键词</th><th>筛选</th><th>来源</th><th>结果</th><th>耗时</th><th>每源状态</th><th></th></tr>
    {{range .Searches}}
    <tr>
      <td class="sub">{{.StartedAt}}</td>
      <td>{{.Keyword}}</td>
      <td class="sub">{{if .Type}}{{.Type}}{{else}}全部{{end}}{{if .Year}} · {{.Year}}{{end}}</td>
      <td>{{.HitSources}}/{{.SourceCount}} 成功</td>
      <td>{{.Total}} 条</td>
      <td>{{.ElapsedMS}}ms</td>
      <td class="sub">{{range .Sources}}<div>{{.Source}}：{{.Status}} · {{.Count}} 条{{if .Error}} · {{.Error}}{{end}}</div>{{end}}</td>
      <td><form class="inline" method="post" action="/search/rerun"><input type="hidden" name="id" value="{{.ID}}"><button>重跑</button></form></td>
    </tr>
    {{end}}
  </table>
  {{else}}<p class="sub">暂无检索历史。</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">入库历史</h3>
  {{if .Landings}}
  <table>
    <tr><th>时间</th><th>片名 / 条目</th><th>来源</th><th>渠道类型</th><th>落地方式</th><th>任务</th><th>状态</th><th>原因</th><th>源链接</th></tr>
    {{range .Landings}}
    <tr>
      <td class="sub">{{.At}}</td>
      <td>{{.Title}}</td>
      <td>{{.Source}}</td>
      <td>{{.PanType}}</td>
      <td>{{.LandingLabel}}</td>
      <td>{{if .TaskID}}#{{.TaskID}}{{else}}—{{end}}</td>
      <td>{{.StateLabel}}</td>
      <td>{{if .Reason}}{{.Reason}}{{else}}—{{end}}</td>
      <td><code>{{.RawURL}}</code></td>
    </tr>
    {{end}}
  </table>
  {{else}}<p class="sub">暂无入库历史。</p>{{end}}
</div>`)
}
