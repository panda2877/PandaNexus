// search_api.go 是 BR-1 资源发现的 REST API 与共享业务逻辑：
// 检索、检索历史与重跑、手动粘贴、来源清单与启停/检查、入库历史。
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/search"
	"pandanexus/internal/store"
)

const (
	unsupportedLinkMsg = "无法识别该链接。支持：115 / 夸克 / 百度分享链接、磁力、.torrent 链接"
	emptyKeywordMsg    = "请输入片名或关键词"
	maxKeywordRunes    = 100
	defaultSearchDir   = "/pandanexus-transfer"
)

// SearchSpecs 把配置里的来源清单转换为 search.SourceSpec（供 serve/服务装配）。
func SearchSpecs(cfg config.Config) []search.SourceSpec {
	specs := make([]search.SourceSpec, 0, len(cfg.Search.Sources))
	for _, s := range cfg.Search.Sources {
		if strings.TrimSpace(s.Name) == "" {
			continue
		}
		opts := map[string]string{}
		for k, v := range s.Options {
			opts[k] = v
		}
		specs = append(specs, search.SourceSpec{
			Name: s.Name, Kind: s.Kind, URL: s.URL, Priority: s.Priority,
			Tags: s.Tags, Enabled: s.Enabled, Options: opts,
		})
	}
	return specs
}

// mergedSearchSpecs 返回检索来源清单：配置内的 search.sources + 已采纳的上游来源（store 持久层）。
// 不改写 config.yaml；同名时以配置为准（配置已有该来源时不再重复并入）。
func (s *Server) mergedSearchSpecs(ctx context.Context) []search.SourceSpec {
	specs := SearchSpecs(s.cfg)
	if s.st == nil {
		return specs
	}
	seen := map[string]bool{}
	for _, sp := range specs {
		seen[sp.Name] = true
	}
	rows, err := s.st.ListAdoptedUpstreamSources(ctx)
	if err != nil {
		return specs
	}
	for _, n := range rows {
		sp := adoptedSourceSpec(n)
		if sp.Name == "" || seen[sp.Name] {
			continue
		}
		seen[sp.Name] = true
		specs = append(specs, sp)
	}
	return specs
}

// SyncSources 在启动时把配置来源（含已采纳的上游来源）Upsert 进 source 表，并做启停状态同步：
// 已存在的来源保留用户手动设置过的 enabled；新来源按配置 enabled 写入。
func (s *Server) SyncSources(ctx context.Context) error {
	if s.st == nil {
		return nil
	}
	var firstErr error
	for _, sp := range s.mergedSearchSpecs(ctx) {
		enabled := sp.Enabled
		if existing, err := s.st.GetSource(ctx, sp.Name); err == nil {
			enabled = existing.Enabled
		} else if !errors.Is(err, sql.ErrNoRows) && err != nil {
			// 忽略不存在，仅记录其它读取错误。
			if firstErr == nil {
				firstErr = err
			}
		}
		src := store.Source{
			Name: sp.Name, Kind: sp.Kind, Priority: sp.Priority, Tags: sp.Tags,
			Enabled: enabled, Status: "ok",
		}
		if err := s.st.UpsertSource(ctx, src); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ---------- 请求体解析 ----------

func decodeJSONOrForm(r *http.Request, dst any) error {
	_ = r.ParseForm()
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			return nil
		}
		return json.Unmarshal(body, dst)
	}
	// 表单：把常见字段映射到 dst（通过二次 JSON 编码最省事）。
	m := map[string]any{}
	for k, vs := range r.Form {
		if len(vs) > 0 {
			m[k] = vs[0]
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// truncateKeyword 去首尾空白并按字符数截断到 100（超出截断并提示）。
func truncateKeyword(raw string) (string, bool) {
	kw := strings.TrimSpace(raw)
	rs := []rune(kw)
	if len(rs) > maxKeywordRunes {
		return string(rs[:maxKeywordRunes]), true
	}
	return kw, false
}

// ---------- 检索 API ----------

type searchAPIRequest struct {
	Keyword string `json:"keyword"`
	Type    string `json:"type"`
	Year    string `json:"year"`
}

// POST /api/v1/search
func (s *Server) handleAPISearch(w http.ResponseWriter, r *http.Request) {
	var req searchAPIRequest
	if err := decodeJSONOrForm(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
		return
	}
	kw, truncated := truncateKeyword(req.Keyword)
	if kw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": emptyKeywordMsg})
		return
	}
	if s.agg == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "检索服务不可用"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	resp, err := s.agg.SearchQuery(ctx, search.Query{Keyword: kw, Type: strings.TrimSpace(req.Type), Year: strings.TrimSpace(req.Year)})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	resp = s.enrichResponse(ctx, resp)
	if truncated {
		w.Header().Set("X-Keyword-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, toAPISearchResponse(resp))
}

// apiSearchSource / apiSearchResponse 保证契约字段在 JSON 中始终出现
// （search.SourceOutcome 的 health/fail_count 带 omitempty，零值时会被省略）。
type apiSearchSource struct {
	Source    string        `json:"source"`
	Status    string        `json:"status"`
	Health    string        `json:"health"`
	FailCount int           `json:"fail_count"`
	ElapsedMS int64         `json:"elapsed_ms"`
	Error     string        `json:"error,omitempty"`
	Items     []search.Item `json:"items"`
}

type apiSearchResponse struct {
	RequestID int64             `json:"request_id"`
	Keyword   string            `json:"keyword"`
	Type      string            `json:"type,omitempty"`
	Year      string            `json:"year,omitempty"`
	ElapsedMS int64             `json:"elapsed_ms"`
	Cached    bool              `json:"cached"`
	Sources   []apiSearchSource `json:"sources"`
}

func toAPISearchResponse(resp search.Response) apiSearchResponse {
	out := apiSearchResponse{
		RequestID: resp.RequestID, Keyword: resp.Keyword, Type: resp.Type, Year: resp.Year,
		ElapsedMS: resp.ElapsedMS, Cached: resp.Cached,
		Sources: make([]apiSearchSource, 0, len(resp.Sources)),
	}
	for _, so := range resp.Sources {
		health := so.Health
		if health == "" {
			if so.Status == "ok" {
				health = "ok"
			} else if so.Status == "degraded" || so.Status == "failed" || so.Status == "timeout" || so.Status == "backoff" {
				health = "degraded"
			}
		}
		items := so.Items
		if items == nil {
			items = []search.Item{}
		}
		out.Sources = append(out.Sources, apiSearchSource{
			Source: so.Source, Status: so.Status, Health: health, FailCount: so.FailCount,
			ElapsedMS: so.ElapsedMS, Error: so.Err, Items: items,
		})
	}
	return out
}

// enrichResponse 用 source 表补全每源健康态与连续失败次数（核心未填时兜底）。
func (s *Server) enrichResponse(ctx context.Context, resp search.Response) search.Response {
	if s.st == nil || len(resp.Sources) == 0 {
		return resp
	}
	rows, err := s.st.ListSources(ctx)
	if err != nil {
		return resp
	}
	byName := map[string]store.Source{}
	for _, row := range rows {
		byName[row.Name] = row
	}
	for i := range resp.Sources {
		so := &resp.Sources[i]
		if row, ok := byName[so.Source]; ok {
			if so.Health == "" {
				so.Health = row.Status
			}
			if so.FailCount == 0 {
				so.FailCount = row.FailCount
			}
		}
	}
	return resp
}

// ---------- 检索历史 / 重跑 API ----------

type sourceHistoryItem struct {
	Source    string `json:"source"`
	Status    string `json:"status"`
	Count     int    `json:"count"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Error     string `json:"error,omitempty"`
}

type searchHistoryItem struct {
	ID          int64               `json:"id"`
	Keyword     string              `json:"keyword"`
	Type        string              `json:"type,omitempty"`
	Year        string              `json:"year,omitempty"`
	StartedAt   string              `json:"started_at"`
	ElapsedMS   int64               `json:"elapsed_ms"`
	HitSources  int                 `json:"hit_sources"`
	SourceCount int                 `json:"source_count"`
	Total       int                 `json:"total"`
	Cached      bool                `json:"cached"`
	Sources     []sourceHistoryItem `json:"sources"`
}

func parseSourceDetail(detailJSON string) []sourceHistoryItem {
	if strings.TrimSpace(detailJSON) == "" {
		return nil
	}
	var out []sourceHistoryItem
	if err := json.Unmarshal([]byte(detailJSON), &out); err != nil {
		return nil
	}
	return out
}

func toSearchHistoryItem(r store.SearchRequest) searchHistoryItem {
	items := parseSourceDetail(r.DetailJSON)
	total := 0
	for _, it := range items {
		total += it.Count
	}
	return searchHistoryItem{
		ID: r.ID, Keyword: r.Keyword, Type: r.Type, Year: r.Year,
		StartedAt: r.StartedAt, ElapsedMS: r.ElapsedMS,
		HitSources: r.HitSources, SourceCount: r.SourceCount,
		Total: total, Sources: items,
	}
}

func parseLimit(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// GET /api/v1/search/history?limit=
func (s *Server) handleAPISearchHistory(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []searchHistoryItem{}, "count": 0})
		return
	}
	rows, err := s.st.ListSearchRequests(r.Context(), parseLimit(r, 50, 500))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]searchHistoryItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, toSearchHistoryItem(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// rerunSearchByID 按历史记录的关键词与筛选条件重跑；SearchQuery 会新增一条历史（不覆盖旧记录）。
func (s *Server) rerunSearchByID(ctx context.Context, id int64) (search.Response, error) {
	if s.st == nil {
		return search.Response{}, errors.New("存储不可用")
	}
	if s.agg == nil {
		return search.Response{}, errors.New("检索服务不可用")
	}
	rows, err := s.st.ListSearchRequests(ctx, 100000)
	if err != nil {
		return search.Response{}, err
	}
	var found *store.SearchRequest
	for i := range rows {
		if rows[i].ID == id {
			found = &rows[i]
			break
		}
	}
	if found == nil {
		return search.Response{}, errors.New("检索历史不存在")
	}
	resp, err := s.agg.SearchQuery(ctx, search.Query{Keyword: found.Keyword, Type: found.Type, Year: found.Year})
	if err != nil {
		return resp, err
	}
	return s.enrichResponse(ctx, resp), nil
}

// POST /api/v1/search/history/{id}/rerun
func (s *Server) handleAPISearchRerun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的历史记录 ID"})
		return
	}
	s.doAPIRerun(w, r, id)
}

type rerunRequest struct {
	ID int64 `json:"id"`
}

// POST /api/v1/search/rerun {id}
func (s *Server) handleAPISearchRerunBody(w http.ResponseWriter, r *http.Request) {
	var req rerunRequest
	if err := decodeJSONOrForm(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
		return
	}
	if req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少历史记录 ID"})
		return
	}
	s.doAPIRerun(w, r, req.ID)
}

func (s *Server) doAPIRerun(w http.ResponseWriter, r *http.Request, id int64) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	resp, err := s.rerunSearchByID(ctx, id)
	if err != nil {
		if strings.Contains(err.Error(), "不存在") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, toAPISearchResponse(resp))
}

// ---------- 手动粘贴（API + 页面共享） ----------

type pasteResponse struct {
	OK        bool              `json:"ok"`
	Action    string            `json:"action"` // submitted | recorded | failed | rejected
	Parsed    search.ParsedLink `json:"parsed"`
	PanType   string            `json:"pan_type,omitempty"`
	Landing   string            `json:"landing,omitempty"`
	TaskID    int64             `json:"task_id,omitempty"`
	TaskState string            `json:"task_state,omitempty"`
	Created   bool              `json:"created,omitempty"`
	RecordID  int64             `json:"record_id,omitempty"`
	Note      string            `json:"note,omitempty"`
	Message   string            `json:"message"`
	Error     string            `json:"error,omitempty"`
	Detail    string            `json:"detail,omitempty"`
	Raw       string            `json:"raw,omitempty"`
}

type pasteAPIRequest struct {
	Raw string `json:"raw"`
}

// POST /api/v1/paste {raw}
func (s *Server) handleAPIPaste(w http.ResponseWriter, r *http.Request) {
	var req pasteAPIRequest
	if err := decodeJSONOrForm(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
		return
	}
	resp, code := s.doPaste(r.Context(), req.Raw)
	if code >= 400 {
		// 保留完整结果字段，同时提供顶层 error 供调用方直接展示。
		if resp.Error == "" {
			resp.Error = resp.Message
		}
	}
	writeJSON(w, code, resp)
}

// doPaste 解析手动粘贴文本并执行对应落地动作（BR-1.3 / 需求 §5）。
func (s *Server) doPaste(ctx context.Context, raw string) (pasteResponse, int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return pasteResponse{Action: "rejected", Message: unsupportedLinkMsg, Error: unsupportedLinkMsg}, http.StatusBadRequest
	}
	pl, err := search.ParsePastedLink(raw)
	if err != nil {
		return pasteResponse{
			Action: "rejected", Raw: raw, Message: unsupportedLinkMsg,
			Error: unsupportedLinkMsg, Detail: err.Error(),
		}, http.StatusBadRequest
	}
	resp := pasteResponse{
		OK: true, Action: "submitted", Parsed: pl, PanType: pl.PanType,
		Landing: pl.Landing, Note: pl.Note, Raw: raw,
	}
	title := raw
	if len([]rune(title)) > 300 {
		title = string([]rune(title)[:300])
	}
	rec := store.LandingRecord{
		Title: title, Source: "手动粘贴", PanType: pl.PanType,
		RawURL: pl.URL, InfoHash: pl.InfoHash,
	}
	insertRecord := func() {
		if s.st == nil {
			return
		}
		if id, err := s.st.InsertLandingRecord(ctx, rec); err == nil {
			resp.RecordID = id
		}
	}

	// 仅展示：百度 / 其他网盘
	if pl.DisplayOnly || pl.Landing == search.LandingDisplay || pl.PanType == "baidu" || pl.PanType == "other" {
		note := pl.Note
		if note == "" {
			if pl.PanType == "baidu" {
				note = "百度网盘仅做发现，当前不落地"
			} else {
				note = "识别为其他网盘，暂不支持落地"
			}
		}
		rec.Landing = search.LandingDisplay
		rec.State = "recorded"
		rec.Reason = note
		insertRecord()
		resp.Action = "recorded"
		resp.Landing = search.LandingDisplay
		resp.Note = note
		resp.Message = note
		return resp, http.StatusOK
	}

	// 种子 / 磁力 → 115 云离线
	if pl.Landing == search.LandingOffline || pl.PanType == "magnet" || pl.PanType == "torrent" {
		rec.Landing = search.LandingOffline
		if s.transfer == nil {
			msg := "提交 115 云离线失败: 转存服务不可用"
			rec.State = "failed"
			rec.Reason = msg
			insertRecord()
			resp.OK = false
			resp.Action = "failed"
			resp.Message = msg
			resp.Error = msg
			return resp, http.StatusBadGateway
		}
		task, created, err := s.transfer.SubmitOffline(ctx, pl.URL, title, "手动粘贴", pl.ExtractCode, nil)
		if err != nil {
			msg := "提交 115 云离线失败: " + err.Error()
			rec.State = "failed"
			rec.Reason = msg
			insertRecord()
			resp.OK = false
			resp.Action = "failed"
			resp.Message = msg
			resp.Error = msg
			return resp, http.StatusBadGateway
		}
		rec.TaskID = task.ID
		rec.State = task.State
		insertRecord()
		resp.Action = "submitted"
		resp.TaskID = task.ID
		resp.TaskState = task.State
		resp.Created = created
		if created {
			resp.Message = fmt.Sprintf("已创建 115 云离线任务 #%d", task.ID)
		} else {
			resp.Message = fmt.Sprintf("该链接已在库 / 已有进行中的任务 #%d", task.ID)
		}
		return resp, http.StatusOK
	}

	// 网盘转存 / 跨盘复制（115 / 夸克）
	rec.Landing = search.LandingTransfer
	if s.transfer == nil {
		msg := "创建转存任务失败: 转存服务不可用"
		rec.State = "failed"
		rec.Reason = msg
		insertRecord()
		resp.OK = false
		resp.Action = "failed"
		resp.Message = msg
		resp.Error = msg
		return resp, http.StatusBadGateway
	}
	kind := "share"
	if pl.PanType == "quark" {
		kind = "crosspan"
	}
	task, created, err := s.transfer.Submit(ctx, pl.URL, defaultSearchDir, kind)
	if err != nil {
		msg := "创建转存任务失败: " + err.Error()
		rec.State = "failed"
		rec.Reason = msg
		insertRecord()
		resp.OK = false
		resp.Action = "failed"
		resp.Message = msg
		resp.Error = msg
		return resp, http.StatusBadGateway
	}
	rec.TaskID = task.ID
	rec.State = task.State
	insertRecord()
	resp.Action = "submitted"
	resp.TaskID = task.ID
	resp.TaskState = task.State
	resp.Created = created
	if !created {
		resp.Message = fmt.Sprintf("该链接已在库 / 已有进行中的任务 #%d", task.ID)
	} else if kind == "crosspan" {
		resp.Message = fmt.Sprintf("已创建夸克→115 跨盘复制任务 #%d", task.ID)
	} else {
		resp.Message = fmt.Sprintf("已创建转存任务 #%d", task.ID)
	}
	return resp, http.StatusOK
}

// ---------- 来源清单 / 启停 / 检查 API ----------

type sourceView struct {
	Name              string   `json:"name"`
	Kind              string   `json:"kind"`
	SupportedChannels []string `json:"supported_channels"`
	Enabled           bool     `json:"enabled"`
	Status            string   `json:"status"`
	Health            string   `json:"health"`
	FailCount         int      `json:"fail_count"`
	LastOKAt          string   `json:"last_ok_at"`
	LastError         string   `json:"last_error"`
	LastCheckedAt     string   `json:"last_checked_at"`
	BackoffUntil      string   `json:"backoff_until,omitempty"`
	AutoDisabled      bool     `json:"auto_disabled"`
	Priority          int      `json:"priority"`
	Tags              string   `json:"tags"`
}

// supportedChannels 从来源类型与标签推导支持渠道（115 / 夸克 / 百度 / 磁力 / 种子 / 其他）。
func supportedChannels(kind, tags string) []string {
	set := map[string]bool{}
	add := func(c string) { set[c] = true }
	for _, t := range strings.Split(tags, ",") {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "115":
			add("115")
		case "quark":
			add("夸克")
		case "baidu":
			add("百度")
		case "other", "ali", "123", "tianyi":
			add("其他网盘")
		case "magnet":
			add("磁力")
		case "torrent", "bt":
			add("种子")
		}
	}
	switch strings.ToLower(kind) {
	case "dmhy", "mikan", "acgrip", "nyaa", "anibt", "animegarden":
		if len(set) == 0 {
			add("磁力")
			add("种子")
		}
	case "tg-channel", "panhub", "melost", "quark4k", "dyyjv", "pansearch", "ouge", "wanou":
		if len(set) == 0 {
			add("115")
			add("夸克")
			add("百度")
			add("其他网盘")
		}
	}
	if len(set) == 0 {
		add("其他网盘")
	}
	order := []string{"115", "夸克", "百度", "其他网盘", "磁力", "种子"}
	out := make([]string, 0, len(set))
	for _, c := range order {
		if set[c] {
			out = append(out, c)
		}
	}
	return out
}

// sourceRows 读取来源清单（合并内存里的最近检查时间）。
func (s *Server) sourceRows(ctx context.Context) ([]store.Source, error) {
	if s.agg != nil {
		return s.agg.Sources(ctx)
	}
	if s.st != nil {
		return s.st.ListSources(ctx)
	}
	return nil, nil
}

func (s *Server) sourceViewOf(row store.Source) sourceView {
	health := row.Status
	if health == "" {
		health = "ok"
	}
	status := health
	if !row.Enabled {
		status = "disabled"
	}
	s.sourceMu.Lock()
	checked := ""
	if t, ok := s.sourceChecked[row.Name]; ok {
		checked = t.UTC().Format(time.RFC3339)
	}
	s.sourceMu.Unlock()
	if checked == "" {
		checked = row.LastOKAt
	}
	return sourceView{
		Name: row.Name, Kind: row.Kind,
		SupportedChannels: supportedChannels(row.Kind, row.Tags),
		Enabled:           row.Enabled,
		Status:            status, Health: health,
		FailCount: row.FailCount, LastOKAt: row.LastOKAt,
		LastError: row.LastError, LastCheckedAt: checked,
		BackoffUntil: row.BackoffUntil, AutoDisabled: row.AutoDisabled, Priority: row.Priority, Tags: row.Tags,
	}
}

func (s *Server) allSourceViews(ctx context.Context) []sourceView {
	rows, err := s.sourceRows(ctx)
	if err != nil {
		return nil
	}
	out := make([]sourceView, 0, len(rows))
	for _, row := range rows {
		out = append(out, s.sourceViewOf(row))
	}
	return out
}

func (s *Server) findSourceRow(ctx context.Context, name string) (store.Source, bool) {
	rows, err := s.sourceRows(ctx)
	if err != nil {
		return store.Source{}, false
	}
	for _, row := range rows {
		if row.Name == name {
			return row, true
		}
	}
	return store.Source{}, false
}

// GET /api/v1/sources
func (s *Server) handleAPISources(w http.ResponseWriter, r *http.Request) {
	items := s.allSourceViews(r.Context())
	if items == nil {
		items = []sourceView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) setSourceEnabled(ctx context.Context, name string, enabled bool) (sourceView, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return sourceView{}, errors.New("来源名不能为空")
	}
	if _, ok := s.findSourceRow(ctx, name); !ok {
		return sourceView{}, errors.New("来源不存在: " + name)
	}
	if s.agg == nil {
		return sourceView{}, errors.New("检索服务不可用")
	}
	if err := s.agg.SetSourceEnabled(ctx, name, enabled); err != nil {
		return sourceView{}, err
	}
	row, ok := s.findSourceRow(ctx, name)
	if !ok {
		return sourceView{}, errors.New("来源不存在: " + name)
	}
	return s.sourceViewOf(row), nil
}

// POST /api/v1/sources/{name}/enable
func (s *Server) handleAPISourceEnable(w http.ResponseWriter, r *http.Request) {
	s.doAPISourceToggle(w, r, true)
}

// POST /api/v1/sources/{name}/disable
func (s *Server) handleAPISourceDisable(w http.ResponseWriter, r *http.Request) {
	s.doAPISourceToggle(w, r, false)
}

func (s *Server) doAPISourceToggle(w http.ResponseWriter, r *http.Request, enabled bool) {
	name := r.PathValue("name")
	view, err := s.setSourceEnabled(r.Context(), name, enabled)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "不存在") {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "name": view.Name, "enabled": view.Enabled, "source": view,
	})
}

// POST /api/v1/sources/{name}/check
func (s *Server) handleAPISourceCheck(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	if _, ok := s.findSourceRow(r.Context(), name); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "来源不存在: " + name})
		return
	}
	if s.agg == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "检索服务不可用"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	s.markSourceChecked(name)
	outcome, err := s.agg.CheckSource(ctx, name)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "检查来源失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "outcome": outcome})
}

func (s *Server) markSourceChecked(name string) {
	s.sourceMu.Lock()
	if s.sourceChecked == nil {
		s.sourceChecked = map[string]time.Time{}
	}
	s.sourceChecked[name] = time.Now()
	s.sourceMu.Unlock()
}

// ---------- 入库历史 API ----------

type landingHistoryItem struct {
	ID       int64  `json:"id"`
	At       string `json:"at"`
	Title    string `json:"title"`
	Source   string `json:"source"`
	PanType  string `json:"pan_type"`
	Landing  string `json:"landing"`
	TaskID   int64  `json:"task_id,omitempty"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	RawURL   string `json:"raw_url,omitempty"`
	InfoHash string `json:"infohash,omitempty"`
}

func toLandingHistoryItem(r store.LandingRecord) landingHistoryItem {
	return landingHistoryItem{
		ID: r.ID, At: r.At, Title: r.Title, Source: r.Source, PanType: r.PanType,
		Landing: r.Landing, TaskID: r.TaskID, State: r.State, Reason: r.Reason,
		RawURL: r.RawURL, InfoHash: r.InfoHash,
	}
}

// GET /api/v1/landing-history?limit=
func (s *Server) handleAPILandingHistory(w http.ResponseWriter, r *http.Request) {
	items := make([]landingHistoryItem, 0)
	if s.st != nil {
		rows, err := s.st.ListLandingRecords(r.Context(), parseLimit(r, 50, 500))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		for _, row := range rows {
			items = append(items, toLandingHistoryItem(row))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}
