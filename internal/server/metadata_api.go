// metadata_api.go BR-4 元数据刮削 REST API（全部经 withAuth）。
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"pandanexus/internal/metadata"
	"pandanexus/internal/store"
)

// metadataItemJSON 是条目 + 刮削状态的 JSON 视图。
type metadataItemJSON struct {
	ID          int64             `json:"id"`
	Title       string            `json:"title"`
	Year        int               `json:"year"`
	Kind        string            `json:"kind"`
	TMDBID      int64             `json:"tmdb_id"`
	State       string            `json:"state"`
	StrmRelPath string            `json:"strm_rel_path"`
	TaskState   string            `json:"task_state,omitempty"`
	TaskReason  string            `json:"task_reason,omitempty"`
	TaskLang    string            `json:"task_lang,omitempty"`
	TaskElapsed int64             `json:"task_elapsed_ms,omitempty"`
	Locks       map[string]string `json:"locked,omitempty"`
}

func itemViewToJSON(v metadataItemView) metadataItemJSON {
	return metadataItemJSON{
		ID: v.ID, Title: v.Title, Year: v.Year, Kind: v.Kind, TMDBID: v.TMDBID,
		State: v.State, StrmRelPath: v.StrmRelPath,
		TaskState: v.TaskState, TaskReason: v.TaskReason, TaskLang: v.TaskLang, TaskElapsed: v.TaskElapsed,
		Locks: v.Locks,
	}
}

// GET /api/v1/metadata/overview
func (s *Server) handleAPIMetadataOverview(w http.ResponseWriter, r *http.Request) {
	ov := metadata.Overview{Source: "tmdb"}
	if svc := s.Metadata(); svc != nil {
		got, err := svc.Overview(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		ov = got
		ov.WriteHits, ov.WriteMisses = svc.FingerprintStats()
	} else if s.st != nil {
		// 未配置 API Key：仍给出缺失条目等可观测信息（BR-4.4）。
		if n, err := s.st.CountMetadataMissing(r.Context()); err == nil {
			ov.MissingCount = n
		}
		if counts, err := s.st.MissingKindCounts(r.Context()); err == nil {
			ov.MissingByKind = counts
		}
	}
	writeJSON(w, http.StatusOK, ov)
}

// GET /api/v1/metadata/items?limit=50
func (s *Server) handleAPIMetadataItems(w http.ResponseWriter, r *http.Request) {
	items, err := s.metadataItems(r.Context(), parseQueryLimit(r, 50))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]metadataItemJSON, 0, len(items))
	for _, v := range items {
		out = append(out, itemViewToJSON(v))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// GET /api/v1/metadata/tasks?limit=50
func (s *Server) handleAPIMetadataTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.st.ListMetadataTasks(r.Context(), parseQueryLimit(r, 50))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": tasks})
}

// GET /api/v1/metadata/missing?limit=50&kind=not_found
// kind 不传返回全部；传则只返回该缺失类型（BR-4.4：区分源断供与网络故障）。
func (s *Server) handleAPIMetadataMissing(w http.ResponseWriter, r *http.Request) {
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" && !store.ValidMissingKind(kind) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "kind 取值非法（可选：" + strings.Join(store.MissingKinds(), ", ") + "）",
		})
		return
	}
	rows, err := s.st.ListMetadataMissingByKind(r.Context(), kind, parseQueryLimit(r, 50))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "kind": kind})
}

// GET /api/v1/metadata/locks?media_item_id=1
func (s *Server) handleAPIMetadataLocksGet(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("media_item_id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的 media_item_id"})
		return
	}
	rows, err := s.st.ListLockedFieldRecords(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows, "fields": metadata.FieldNames()})
}

type apiLockRequest struct {
	MediaItemID int64  `json:"media_item_id"`
	Field       string `json:"field"`
	Value       string `json:"value"`
	Rescrape    bool   `json:"rescrape"`
}

// PUT /api/v1/metadata/locks —— 写入字段级锁定（BR-4.5）。
func (s *Server) handleAPIMetadataLocksPut(w http.ResponseWriter, r *http.Request) {
	var req apiLockRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	if req.MediaItemID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的 media_item_id"})
		return
	}
	field := strings.TrimSpace(req.Field)
	if !metadata.ValidField(field) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "字段不可锁定（可选：" + strings.Join(metadata.FieldNames(), ", ") + "）"})
		return
	}
	value := strings.TrimSpace(req.Value)
	if value == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "锁定值不能为空"})
		return
	}
	if err := s.st.UpsertLockedField(r.Context(), store.LockedField{
		MediaItemID: req.MediaItemID, Field: field, Value: value, Source: "manual",
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if req.Rescrape {
		s.enqueueMetadataItem(r, req.MediaItemID)
	}
	rows, _ := s.st.ListLockedFieldRecords(r.Context(), req.MediaItemID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": rows})
}

// DELETE /api/v1/metadata/locks?media_item_id=1&field=title —— 解除锁定。
func (s *Server) handleAPIMetadataLocksDelete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, err := strconv.ParseInt(strings.TrimSpace(q.Get("media_item_id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的 media_item_id"})
		return
	}
	field := strings.TrimSpace(q.Get("field"))
	if field == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 field"})
		return
	}
	if err := s.st.DeleteLockedField(r.Context(), id, field); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/v1/metadata/scrape —— 立即刮削一个条目（同步执行，返回落地结果）。
func (s *Server) handleAPIMetadataScrape(w http.ResponseWriter, r *http.Request) {
	svc := s.Metadata()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "刮削服务未启动（缺少 TMDB API Key）"})
		return
	}
	var body struct {
		MediaItemID int64 `json:"media_item_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	if body.MediaItemID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效的 media_item_id"})
		return
	}
	req, err := s.metadataRequestFor(r.Context(), body.MediaItemID)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	res, err := svc.Scrape(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"state":      res.State,
		"reason":     res.Reason,
		"lang":       res.Lang,
		"written":    res.Written,
		"skipped":    res.Skipped,
		"elapsed_ms": res.ElapsedMS,
	})
}

// POST /api/v1/metadata/scrape-all —— 把可刮削条目全部入队（异步，串行消费）。
func (s *Server) handleAPIMetadataScrapeAll(w http.ResponseWriter, r *http.Request) {
	svc := s.Metadata()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "刮削服务未启动（缺少 TMDB API Key）"})
		return
	}
	limit := s.cfg.Metadata.BatchLimit
	if limit <= 0 {
		limit = 200
	}
	items, err := s.st.ListMediaItemsForScrape(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	queued := 0
	for _, mi := range items {
		dir, epDir := metadata.TargetDirs(mi.StrmRelPath)
		if dir == "" {
			continue
		}
		season, episode := metadata.ParseSE(mi.StrmRelPath)
		svc.Enqueue(metadata.Request{
			MediaItemID: mi.ID, TMDBID: mi.TMDBID, Kind: mi.Kind,
			DirRel: dir, EpisodeDir: epDir, Season: season, Episode: episode,
		})
		queued++
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queued": queued})
}

// enqueueMetadataItem 把一个条目入队（供接口与页面复用；失败时静默）。
func (s *Server) enqueueMetadataItem(r *http.Request, itemID int64) {
	svc := s.Metadata()
	if svc == nil {
		return
	}
	req, err := s.metadataRequestFor(r.Context(), itemID)
	if err != nil {
		return
	}
	svc.Enqueue(req)
}

var errMetadataNotReady = errors.New("metadata: 刮削服务未就绪")
