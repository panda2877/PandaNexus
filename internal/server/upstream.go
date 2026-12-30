// upstream.go 是 BR-1 §8「上游来源变更提示」的接线与展示：
// 定时同步（serve 常驻低频循环）、REST API（列表 + 手动触发）、/sources 页展示区块。
// 只产出提示，不自动改代码；同步失败只记日志/结果，不中断服务。
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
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
	ID          int64  `json:"id"`
	Repo        string `json:"repo"`
	SHA         string `json:"sha"`
	Kind        string `json:"kind"`
	KindLabel   string `json:"kind_label"`
	Plugin      string `json:"plugin"`
	Title       string `json:"title"`
	SeenAt      string `json:"seen_at"`
	Adopted     bool   `json:"adopted"`
	AdoptedName string `json:"adopted_name,omitempty"`
	AdoptedURL  string `json:"adopted_url,omitempty"`
	AdoptedAt   string `json:"adopted_at,omitempty"`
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
		Adopted: n.Adopted, AdoptedName: n.AdoptedName, AdoptedURL: n.AdoptedURL, AdoptedAt: n.AdoptedAt,
	}
}

// upstreamNoticeView 是 SSR 页面的提示行视图。
type upstreamNoticeView struct {
	ID          int64
	Repo        string
	SHA         string
	Kind        string
	KindLabel   string
	Plugin      string
	Title       string
	SeenAt      string
	Adopted     bool
	AdoptedName string
}

func upstreamNoticeViews(rows []store.UpstreamNotice) []upstreamNoticeView {
	out := make([]upstreamNoticeView, 0, len(rows))
	for _, n := range rows {
		out = append(out, upstreamNoticeView{
			ID: n.ID, Repo: n.Repo, SHA: n.SHA, Kind: n.Kind, KindLabel: upstreamKindLabel(n.Kind),
			Plugin: n.Plugin, Title: n.Title, SeenAt: n.SeenAt,
			Adopted: n.Adopted, AdoptedName: n.AdoptedName,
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
	client := s.outboundClient(upstreamFeedHTTPTimeout)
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

// ---------- 上游提示「采纳」（BR-1 §8） ----------

// 内置 PanHub 站点适配器 kind：buildSources 支持直接以站点名作 kind（见 internal/search/sources.go）。
var panHubSiteKinds = map[string]bool{
	"melost": true, "quark4k": true, "dyyjv": true, "pansearch": true, "ouge": true, "wanou": true,
}

const adoptedPanHubTags = "pan,115,quark,baidu,other"
const adoptedSourcePriority = 20

// deriveAdoptedSource 从一条上游提示推导出可并入来源清单的适配器配置。
// 仅 PanHub 插件目录仓库的插件提示可推导：插件名/URL 映射到内置 PanHub 站点适配器（kind=站点名）。
// 映射不到内置站点的插件仍登记为 panhub 来源（适配器侧按未知 site 忽略，见文档边界）。
func deriveAdoptedSource(n store.UpstreamNotice, urlOverride string) (search.SourceSpec, error) {
	plugin := strings.TrimSpace(n.Plugin)
	if plugin == "" {
		return search.SourceSpec{}, errors.New("该提示未提到具体插件名，无法推导来源")
	}
	if n.Kind == "removed" {
		return search.SourceSpec{}, errors.New("该提示为源移除变更，不支持采纳")
	}
	if !strings.Contains(strings.ToLower(n.Repo), "panhub") {
		return search.SourceSpec{}, errors.New("仅支持采纳 PanHub 插件目录仓库的提示（仓库 " + n.Repo + " 的索引器定义未接入本仓库适配器）")
	}
	rawURL := strings.TrimSpace(urlOverride)
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return search.SourceSpec{}, errors.New("URL 无效: " + rawURL)
		}
	}
	site := search.InferPanHubSite(plugin, rawURL)
	kind := "panhub"
	if panHubSiteKinds[site] {
		kind = site
	}
	return search.SourceSpec{
		Name: plugin, Kind: kind, URL: rawURL, Enabled: true,
		Priority: adoptedSourcePriority, Tags: adoptedPanHubTags,
	}, nil
}

// adoptedSourceSpec 把已采纳记录还原成检索来源配置（恒为启用态）。
func adoptedSourceSpec(n store.UpstreamNotice) search.SourceSpec {
	kind := strings.TrimSpace(n.AdoptedKind)
	if kind == "" {
		kind = "panhub"
	}
	return search.SourceSpec{
		Name: strings.TrimSpace(n.AdoptedName), Kind: kind, URL: strings.TrimSpace(n.AdoptedURL),
		Enabled: true, Priority: adoptedSourcePriority, Tags: adoptedPanHubTags,
	}
}

// registerAdoptedSource 把刚采纳的来源登记到 source 表并（构建成功时）注册进运行期聚合器，
// 使其立即参与下一次检索。同名来源保留既有启停态。
func (s *Server) registerAdoptedSource(ctx context.Context, spec search.SourceSpec) {
	if spec.Name == "" {
		return
	}
	if s.st != nil {
		enabled := spec.Enabled
		if existing, err := s.st.GetSource(ctx, spec.Name); err == nil {
			enabled = existing.Enabled
		} else if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("serve: 采纳来源 %s 读取既有状态失败: %v", spec.Name, err)
		}
		if err := s.st.UpsertSource(ctx, store.Source{
			Name: spec.Name, Kind: spec.Kind, Priority: spec.Priority, Tags: spec.Tags,
			Enabled: enabled, Status: "ok",
		}); err != nil {
			log.Printf("serve: 采纳来源 %s 落库失败: %v", spec.Name, err)
		}
	}
	if s.agg == nil || s.agg.Has(spec.Name) {
		return
	}
	built := search.BuildSources([]search.SourceSpec{spec}, s.outboundClient(15*time.Second))
	if len(built) == 0 {
		log.Printf("serve: 采纳来源 %s（kind=%s）暂无可用适配器，已登记但不参与检索", spec.Name, spec.Kind)
		return
	}
	s.agg.Register(built[0])
}

// upstreamAdoptResult 是一次（单条或批量）采纳的结果汇总。
type upstreamAdoptResult struct {
	Adopted int      `json:"adopted"`
	Skipped int      `json:"skipped"`
	Sources []string `json:"sources"`
	Errors  []string `json:"errors"`
}

// adoptUpstreamNotices 采纳一批提示：新来源以适配器形式并入来源清单并启用。
// 幂等：已采纳的提示再次采纳计入 Skipped，不重复加来源；不可推导的提示记入 Errors。
func (s *Server) adoptUpstreamNotices(ctx context.Context, ids []int64, urlOverride string) upstreamAdoptResult {
	res := upstreamAdoptResult{Sources: []string{}, Errors: []string{}}
	if s.st == nil {
		res.Errors = append(res.Errors, "存储不可用")
		return res
	}
	seenID := map[int64]bool{}
	seenSrc := map[string]bool{}
	for _, id := range ids {
		if seenID[id] {
			res.Skipped++
			continue
		}
		seenID[id] = true
		n, err := s.st.GetUpstreamNotice(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				res.Errors = append(res.Errors, fmt.Sprintf("提示 #%d 不存在", id))
			} else {
				res.Errors = append(res.Errors, fmt.Sprintf("提示 #%d 读取失败: %v", id, err))
			}
			continue
		}
		if n.Adopted {
			res.Skipped++
			continue
		}
		spec, derr := deriveAdoptedSource(n, urlOverride)
		if derr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("提示 #%d：%s", id, derr.Error()))
			continue
		}
		changed, merr := s.st.MarkUpstreamNoticeAdopted(ctx, id, spec.Name, spec.Kind, spec.URL)
		if merr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("提示 #%d 采纳失败: %v", id, merr))
			continue
		}
		if !changed {
			res.Skipped++
			continue
		}
		s.registerAdoptedSource(ctx, spec)
		res.Adopted++
		if !seenSrc[spec.Name] {
			seenSrc[spec.Name] = true
			res.Sources = append(res.Sources, spec.Name)
		}
	}
	return res
}

// POST /api/v1/upstream/notices/{id}/adopt — 单个提示采纳；可选 JSON 字段 url 覆盖站点地址。
func (s *Server) handleAPIUpstreamNoticeAdopt(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储不可用"})
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "提示 id 无效"})
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := decodeJSONOrForm(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体解析失败: " + err.Error()})
		return
	}
	if _, err := s.st.GetUpstreamNotice(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("提示 #%d 不存在", id)})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	res := s.adoptUpstreamNotices(r.Context(), []int64{id}, strings.TrimSpace(body.URL))
	if res.Adopted == 0 && res.Skipped == 0 && len(res.Errors) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "adopted": res.Adopted, "skipped": res.Skipped,
			"sources": res.Sources, "errors": res.Errors, "error": strings.Join(res.Errors, "；"),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "adopted": res.Adopted, "skipped": res.Skipped,
		"sources": res.Sources, "errors": res.Errors,
	})
}

// POST /api/v1/upstream/adopt — 批量采纳；body 支持 JSON {"ids":[1,2]} 或表单 ids=1,2。
func (s *Server) handleAPIUpstreamAdopt(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "存储不可用"})
		return
	}
	ids, err := parseAdoptIDs(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids 不能为空"})
		return
	}
	res := s.adoptUpstreamNotices(r.Context(), ids, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "adopted": res.Adopted, "skipped": res.Skipped,
		"sources": res.Sources, "errors": res.Errors,
	})
}

// parseAdoptIDs 解析批量采纳的 ids：JSON 数组或数字、或表单/查询串 ids=1,2。
func parseAdoptIDs(r *http.Request) ([]int64, error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var jsonIDs []int64
	if strings.Contains(ct, "application/json") {
		body, err := readLimitedBody(r)
		if err != nil {
			return nil, err
		}
		var payload struct {
			IDs json.RawMessage `json:"ids"`
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, errors.New("请求体解析失败: " + err.Error())
			}
		}
		if len(payload.IDs) > 0 {
			// 兼容 [1,2] 与 ["1","2"]（编码后统一解析）。
			if err := json.Unmarshal(payload.IDs, &jsonIDs); err != nil {
				var strs []string
				if err2 := json.Unmarshal(payload.IDs, &strs); err2 != nil {
					return nil, errors.New("ids 解析失败: " + err.Error())
				}
				for _, s := range strs {
					s = strings.TrimSpace(s)
					if s == "" {
						continue
					}
					id, err := strconv.ParseInt(s, 10, 64)
					if err != nil {
						return nil, errors.New("ids 含无效 id: " + s)
					}
					jsonIDs = append(jsonIDs, id)
				}
			}
		}
		return jsonIDs, nil
	}
	_ = r.ParseForm()
	for _, raw := range r.Form["ids"] {
		for _, s := range strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || c == ' ' || c == '\n' || c == '\t' }) {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, errors.New("ids 含无效 id: " + s)
			}
			jsonIDs = append(jsonIDs, id)
		}
	}
	return jsonIDs, nil
}

func readLimitedBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return io.ReadAll(io.LimitReader(r.Body, 1<<20))
}

// POST /sources/upstream/adopt — /sources 页提示行的「采纳」按钮（SSR form POST）。
func (s *Server) handleSourcesUpstreamAdopt(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	idRaw := strings.TrimSpace(r.FormValue("id"))
	id, err := strconv.ParseInt(idRaw, 10, 64)
	if err != nil || id <= 0 {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape("提示 id 无效"), http.StatusSeeOther)
		return
	}
	res := s.adoptUpstreamNotices(r.Context(), []int64{id}, strings.TrimSpace(r.FormValue("url")))
	if res.Adopted == 0 && res.Skipped == 0 && len(res.Errors) > 0 {
		http.Redirect(w, r, "/sources?bad=1&msg="+url.QueryEscape("采纳失败: "+strings.Join(res.Errors, "；")), http.StatusSeeOther)
		return
	}
	if res.Adopted == 0 && res.Skipped > 0 {
		http.Redirect(w, r, "/sources?msg="+url.QueryEscape("该提示已采纳，来源不重复添加"), http.StatusSeeOther)
		return
	}
	msg := "已采纳来源 " + strings.Join(res.Sources, "、") + "，下一次检索即生效"
	http.Redirect(w, r, "/sources?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}
