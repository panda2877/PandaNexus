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

var searchScopeOptions = []struct{ Value, Label string }{
	{"all", "全部来源"},
	{"pan", "仅网盘综合源"},
	{"anime", "仅动漫 BT 源"},
}

func buildScopeOptions(cur string) []typeOption {
	cur = search.NormalizeScope(cur)
	out := make([]typeOption, 0, len(searchScopeOptions))
	for _, o := range searchScopeOptions {
		out = append(out, typeOption{Value: o.Value, Label: o.Label, Selected: o.Value == cur})
	}
	return out
}

func scopeLabel(v string) string {
	switch search.NormalizeScope(v) {
	case "pan":
		return "仅网盘综合源"
	case "anime":
		return "仅动漫 BT 源"
	default:
		return "全部来源"
	}
}

// faultShortReason 把底层超时/网络错误压成简短中文标签，原始报错放到折叠详情里。
func faultShortReason(v searchSourceView) string {
	switch v.Status {
	case "timeout":
		return "请求超时"
	case "backoff":
		return "退避冷却中"
	case "skipped":
		return "已停用"
	}
	msg := strings.ToLower(v.Err)
	switch {
	case strings.Contains(msg, "403") || strings.Contains(msg, "forbidden"):
		return "HTTP 403 拒绝访问"
	case strings.Contains(msg, "404"):
		return "HTTP 404"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "连接超时"
	case v.Status == "failed":
		return "请求失败"
	default:
		return v.StatusLabel
	}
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
	PreviewHidden bool // 每组第 11 条起默认折叠展示（展开或筛选时显示）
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
	HasMore       bool
	Items         []searchItemView
	Headline      string
	HeadlineClass string
	EmptyText     string
	IsOK          bool
	Cached        bool
	ShortReason   string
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
	Q            string
	Type         string
	Year         string
	Scope        string
	TargetDir    string
	Types        []typeOption
	ScopeOptions []typeOption
	ScopeLabel   string
	Searched     bool
	Cached       bool
	Truncated    bool
	ElapsedMS    int64
	Sources      []searchSourceView

	Total        int
	OKCount      int
	FailCount    int
	ResultCount  int
	AllDisabled  bool
	AllFailed    bool
	AllOKEmpty   bool
	PartialEmpty bool

	ExcludedByScope int
	HitSources      []searchSourceView
	EmptySources    []searchSourceView
	FaultSources    []searchSourceView
	SkippedSources  []searchSourceView

	Err       string
	Paste     pasteResultView
	PasteRaw  string
	OpenPaste bool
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
			previewHidden := len(sv.Items) >= 10
			iv := searchItemView{
				Source: it.Source, Title: it.Title, ShareURL: it.ShareURL,
				PanType: it.PanType, PanTypeLabel: panTypeLabel(it.PanType),
				Quality: it.Quality, Size: it.Size, PublishedAt: it.PublishedAt,
				ExtractCode: it.ExtractCode, InLibrary: it.InLibrary, InLibraryNote: it.InLibraryNote,
				AlsoInSources: strings.Join(it.AlsoInSources, "、"),
				Landing:       landing, LandingLabel: landingLabel(landing),
				PreviewHidden: previewHidden,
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
		sv.HasMore = sv.Count > 10
		sv.ShortReason = faultShortReason(sv)
		v.Sources = append(v.Sources, sv)
		switch {
		case sv.Status == "skipped":
			v.SkippedSources = append(v.SkippedSources, sv)
		case sv.Count > 0:
			v.HitSources = append(v.HitSources, sv)
		case sv.IsOK:
			v.EmptySources = append(v.EmptySources, sv)
		default:
			v.FaultSources = append(v.FaultSources, sv)
		}
	}
	v.Scope = search.NormalizeScope(resp.Scope)
	v.ScopeOptions = buildScopeOptions(v.Scope)
	v.ScopeLabel = scopeLabel(v.Scope)
	v.ExcludedByScope = resp.ExcludedByScope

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
	if v.Scope == "" {
		v.Scope = search.NormalizeScope(r.URL.Query().Get("scope"))
	}
	if v.ScopeOptions == nil {
		v.ScopeOptions = buildScopeOptions(v.Scope)
	}
	if v.ScopeLabel == "" {
		v.ScopeLabel = scopeLabel(v.Scope)
	}
	if v.Paste.Message != "" || r.URL.Query().Get("paste") == "1" {
		v.OpenPaste = true
	}
	s.render(w, r, "search", "search", "搜盘", v)
}

// GET /search
func (s *Server) handleSearchPage(w http.ResponseWriter, r *http.Request) {
	rawQ := r.URL.Query().Get("q")
	q, truncated := truncateKeyword(rawQ)
	typ := validSearchType(strings.TrimSpace(r.URL.Query().Get("type")))
	year := strings.TrimSpace(r.URL.Query().Get("year"))
	scope := search.NormalizeScope(r.URL.Query().Get("scope"))
	targetDir := r.URL.Query().Get("target_dir")
	v := searchPageView{
		Q: q, Type: typ, Year: year, Scope: scope, TargetDir: targetDir,
		Types: buildTypeOptions(typ), ScopeOptions: buildScopeOptions(scope), ScopeLabel: scopeLabel(scope), Truncated: truncated,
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
	resp, err := s.agg.SearchQuery(r.Context(), search.Query{Keyword: q, Type: typ, Year: year, Scope: scope})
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
	v.Scope = scope
	v.ScopeOptions = buildScopeOptions(scope)
	v.ScopeLabel = scopeLabel(scope)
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
	Sources       []sourcePageRow
	AutoProbeText string
	Msg           string
	MsgBad        bool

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
	v.AutoProbeText = s.sourceAutoProbeText()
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

func (s *Server) sourceAutoProbeText() string {
	c := s.cfg.Search
	if c.SourceProbeIntervalSec <= 0 {
		return "后台自动巡检当前已关闭（search.source_probe_interval_sec=0）；来源启停仅由手动控制。"
	}
	ivMin := c.SourceProbeIntervalSec / 60
	if ivMin <= 0 {
		ivMin = 1
	}
	rvMin := c.SourceReviveIntervalSec / 60
	if rvMin <= 0 {
		rvMin = 120
	}
	afterH := c.AutoDisableAfterHours
	if afterH <= 0 {
		afterH = 24
	}
	maxF := c.AutoDisableFailCount
	if maxF <= 0 {
		maxF = 20
	}
	return fmt.Sprintf("后台每 %d 分钟自动巡检来源；连续失效满 %d 小时或连续失败满 %d 次自动停用（标「自动停用」），自动停用的源每 %d 分钟做一次恢复探测，通了自动启用；手动启停始终优先。",
		ivMin, afterH, maxF, rvMin)
}
