// organize_api.go BR-3 整理与分类 REST API（全部经 withAuth）。
package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"pandanexus/internal/organize"
)

// organizeResultJSON 是整理结果（Scan/Rematch）的 JSON 视图。
type organizeResultJSON struct {
	TaskID         int64               `json:"task_id"`
	MediaItemID    int64               `json:"media_item_id"`
	State          string              `json:"state"`
	Reason         string              `json:"reason,omitempty"`
	TargetPath     string              `json:"target_path,omitempty"`
	TargetAbsPath  string              `json:"target_abs_path,omitempty"`
	Category       string              `json:"category,omitempty"`
	CandidateCount int                 `json:"candidate_count"`
	Score          float64             `json:"score"`
	ElapsedMS      int64               `json:"elapsed_ms"`
	Match          *organize.Candidate `json:"match,omitempty"`
}

func resultToJSON(res organize.Result) organizeResultJSON {
	return organizeResultJSON{
		TaskID:         res.TaskID,
		MediaItemID:    res.MediaItemID,
		State:          res.State,
		Reason:         res.Reason,
		TargetPath:     res.TargetRelPath,
		TargetAbsPath:  res.TargetAbsPath,
		Category:       res.Category,
		CandidateCount: res.CandidateCnt,
		Score:          res.Score,
		ElapsedMS:      res.ElapsedMS,
		Match:          res.Match,
	}
}

type organizeTaskJSON struct {
	ID          int64  `json:"id"`
	MediaItemID int64  `json:"media_item_id"`
	SrcPath     string `json:"src_path"`
	TargetPath  string `json:"target_path"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	TMDBID      int64  `json:"tmdb_id"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type unmatchedItemJSON struct {
	ID          int64  `json:"id"`
	MediaItemID int64  `json:"media_item_id"`
	SrcPath     string `json:"src_path"`
	FileName    string `json:"file_name"`
	ParsedJSON  string `json:"parsed_json"`
	Reason      string `json:"reason"`
	State       string `json:"state"`
	ResolvedAt  string `json:"resolved_at"`
	CreatedAt   string `json:"created_at"`
}

func parseQueryLimit(r *http.Request, def int) int {
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// GET /api/v1/organize/overview
func (s *Server) handleAPIOrganizeOverview(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	ov, err := svc.Overview(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ov)
}

// GET /api/v1/organize/tasks?limit=50
func (s *Server) handleAPIOrganizeTasks(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store 未配置"})
		return
	}
	tasks, err := s.st.ListOrganizeTasks(r.Context(), parseQueryLimit(r, 50))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]organizeTaskJSON, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, organizeTaskJSON{
			ID: t.ID, MediaItemID: t.MediaItemID, SrcPath: t.SrcPath, TargetPath: t.TargetPath,
			State: t.State, Reason: t.Reason, TMDBID: t.TMDBID, ElapsedMS: t.ElapsedMS,
			CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// GET /api/v1/organize/unmatched?all=1&limit=50
func (s *Server) handleAPIOrganizeUnmatched(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store 未配置"})
		return
	}
	onlyOpen := r.URL.Query().Get("all") != "1"
	rows, err := s.st.ListUnmatchedItems(r.Context(), onlyOpen, parseQueryLimit(r, 50))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]unmatchedItemJSON, 0, len(rows))
	for _, u := range rows {
		items = append(items, unmatchedItemJSON{
			ID: u.ID, MediaItemID: u.MediaItemID, SrcPath: u.SrcPath, FileName: u.FileName,
			ParsedJSON: u.ParsedJSON, Reason: u.Reason, State: u.State,
			ResolvedAt: u.ResolvedAt, CreatedAt: u.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// POST /api/v1/organize/scan
func (s *Server) handleAPIOrganizeScan(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	results, err := svc.Scan(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]organizeResultJSON, 0, len(results))
	for _, res := range results {
		items = append(items, resultToJSON(res))
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": items})
}

// GET /api/v1/organize/candidates?query=&imdb_id=&year=&kind=
func (s *Server) handleAPIOrganizeCandidates(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	q := r.URL.Query()
	year := 0
	if raw := strings.TrimSpace(q.Get("year")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "year 非法"})
			return
		}
		year = n
	}
	opt := organize.RematchOptions{
		Query:  strings.TrimSpace(q.Get("query")),
		IMDbID: strings.TrimSpace(q.Get("imdb_id")),
		Year:   year,
		Kind:   strings.TrimSpace(q.Get("kind")),
	}
	if opt.Query == "" && opt.IMDbID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少检索词（query 或 imdb_id）"})
		return
	}
	cands, err := svc.Candidates(r.Context(), opt)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if cands == nil {
		cands = []organize.ScoredCandidate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": cands})
}

type apiRematchRequest struct {
	UnmatchedID int64               `json:"unmatched_id"`
	Query       string              `json:"query"`
	IMDbID      string              `json:"imdb_id"`
	Year        int                 `json:"year"`
	Kind        string              `json:"kind"`
	Candidate   *organize.Candidate `json:"candidate"`
}

// POST /api/v1/organize/rematch
func (s *Server) handleAPIOrganizeRematch(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	var req apiRematchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	if req.UnmatchedID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的 unmatched_id"})
		return
	}
	opt := organize.RematchOptions{
		Query:     strings.TrimSpace(req.Query),
		IMDbID:    strings.TrimSpace(req.IMDbID),
		Year:      req.Year,
		Kind:      strings.TrimSpace(req.Kind),
		Candidate: req.Candidate,
	}
	if opt.Candidate == nil && opt.Query == "" && opt.IMDbID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少候选或检索词（candidate / query / imdb_id）"})
		return
	}
	res, err := svc.Rematch(r.Context(), req.UnmatchedID, opt)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	var match any
	if res.Match != nil {
		match = res.Match
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"state":       res.State,
		"target_path": res.TargetRelPath,
		"reason":      res.Reason,
		"category":    res.Category,
		"match":       match,
	})
}

// GET /api/v1/organize/rules
func (s *Server) handleAPIOrganizeRulesGet(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	rs := svc.Rules(r.Context())
	rules := rs.Rules
	if rules == nil {
		rules = []organize.Rule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rules":    rules,
		"declared": rs.DeclaredTargets(),
	})
}

// PUT /api/v1/organize/rules
func (s *Server) handleAPIOrganizeRulesPut(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	var rs organize.RuleSet
	if err := json.NewDecoder(r.Body).Decode(&rs); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "规则 JSON 解析失败: " + err.Error()})
		return
	}
	if err := svc.SetRules(r.Context(), rs); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rules := svc.Rules(r.Context()).Rules
	if rules == nil {
		rules = []organize.Rule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rules": rules})
}

// GET /api/v1/organize/categories
func (s *Server) handleAPIOrganizeCategories(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "整理服务未配置"})
		return
	}
	rs := svc.Rules(r.Context())
	declared := rs.DeclaredTargets()
	if declared == nil {
		declared = []string{}
	}
	actual := []string{}
	if s.st != nil {
		if a, err := s.st.ListMediaItemCategories(r.Context()); err == nil && a != nil {
			actual = a
		}
	}
	onlyDeclared, onlyActual := rs.CompareCategories(actual)
	if onlyDeclared == nil {
		onlyDeclared = []string{}
	}
	if onlyActual == nil {
		onlyActual = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"declared":      declared,
		"actual":        actual,
		"only_declared": onlyDeclared,
		"only_actual":   onlyActual,
	})
}
