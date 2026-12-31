package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

// snapshot.go BR-11.4 配置快照：采集、存储、差异对比（API + SSR 页面 + 导航入口）。

// collectSnapshot 采集当前真实配置快照（已脱敏）。
func (s *Server) collectSnapshot(ctx context.Context) report.Snapshot {
	proxySummary := ""
	if s.proxyMgr != nil {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		groups, nodes, rules, err := s.proxyMgr.Summary(cctx)
		cancel()
		if err == nil {
			proxySummary = fmt.Sprintf("节点数=%d 策略组数=%d 规则数=%d", nodes, groups, rules)
		} else {
			// 不把错误原文（可能含控制口地址）写进快照。
			proxySummary = "节点数/策略组数/规则数不可用（控制口不可达或未配置）"
		}
	}
	return report.CollectSnapshot(ctx, report.SnapshotOptions{
		Config:       s.cfg,
		Store:        s.st,
		ProxySummary: proxySummary,
	})
}

// ---------- REST API ----------

type snapshotSummaryJSON struct {
	ID        int64  `json:"id"`
	SHA       string `json:"sha"`
	CreatedAt string `json:"created_at"`
}

func toSnapshotSummary(c store.ConfigSnapshot) snapshotSummaryJSON {
	return snapshotSummaryJSON{ID: c.ID, SHA: c.SHA, CreatedAt: c.CreatedAt}
}

// handleAPISnapshots GET /api/v1/snapshots?limit=N 列出最近快照（sha 摘要）。
func (s *Server) handleAPISnapshots(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据库未初始化"})
		return
	}
	limit := 20
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	rows, err := s.st.LatestConfigSnapshots(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]snapshotSummaryJSON, 0, len(rows))
	for _, c := range rows {
		out = append(out, toSnapshotSummary(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// handleAPISnapshotCreate POST /api/v1/snapshots 采集并保存一份快照。
func (s *Server) handleAPISnapshotCreate(w http.ResponseWriter, r *http.Request) {
	if s.st == nil || s.report == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "服务未初始化"})
		return
	}
	snap := s.collectSnapshot(r.Context())
	id, sha, err := s.report.SaveSnapshot(r.Context(), snap)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	if c, gerr := s.st.GetConfigSnapshot(r.Context(), id); gerr == nil {
		createdAt = c.CreatedAt
	}
	writeJSON(w, http.StatusCreated, snapshotSummaryJSON{ID: id, SHA: sha, CreatedAt: createdAt})
}

// handleAPISnapshotGet GET /api/v1/snapshots/{id} 详情（含快照内容 JSON）。
func (s *Server) handleAPISnapshotGet(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据库未初始化"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "快照 id 非法"})
		return
	}
	c, err := s.st.GetConfigSnapshot(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "快照不存在"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var content any
	if jerr := json.Unmarshal([]byte(c.ContentJSON), &content); jerr != nil {
		content = c.ContentJSON
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": c.ID, "sha": c.SHA, "created_at": c.CreatedAt, "content": content,
	})
}

// snapshotDiffResponse 是差异对比结果。
type snapshotDiffResponse struct {
	A     int64    `json:"a"`
	B     int64    `json:"b"`
	ShaA  string   `json:"sha_a"`
	ShaB  string   `json:"sha_b"`
	Equal bool     `json:"equal"`
	Diff  []string `json:"diff"`
}

// loadSnapshotDiff 读取两份快照并对比；返回 sentinel 状态码 0 表示成功。
func (s *Server) loadSnapshotDiff(ctx context.Context, idA, idB int64) (snapshotDiffResponse, int, string) {
	resp := snapshotDiffResponse{A: idA, B: idB, Diff: []string{}}
	if idA <= 0 || idB <= 0 {
		return resp, http.StatusBadRequest, "需要 a 与 b 两个快照 id"
	}
	ca, err := s.st.GetConfigSnapshot(ctx, idA)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return resp, http.StatusNotFound, fmt.Sprintf("快照 %d 不存在", idA)
		}
		return resp, http.StatusInternalServerError, err.Error()
	}
	cb, err := s.st.GetConfigSnapshot(ctx, idB)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return resp, http.StatusNotFound, fmt.Sprintf("快照 %d 不存在", idB)
		}
		return resp, http.StatusInternalServerError, err.Error()
	}
	diffs, derr := report.DiffSnapshots(ca.ContentJSON, cb.ContentJSON)
	if derr != nil {
		return resp, http.StatusInternalServerError, derr.Error()
	}
	if diffs == nil {
		diffs = []string{}
	}
	resp.ShaA, resp.ShaB = ca.SHA, cb.SHA
	resp.Diff = diffs
	resp.Equal = len(diffs) == 0
	return resp, 0, ""
}

// handleAPISnapshotDiff GET /api/v1/snapshots/diff?a=&b= 对比两份快照。
func (s *Server) handleAPISnapshotDiff(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据库未初始化"})
		return
	}
	q := r.URL.Query()
	idA, errA := strconv.ParseInt(strings.TrimSpace(q.Get("a")), 10, 64)
	idB, errB := strconv.ParseInt(strings.TrimSpace(q.Get("b")), 10, 64)
	if errA != nil || errB != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要 a 与 b 两个快照 id"})
		return
	}
	resp, code, msg := s.loadSnapshotDiff(r.Context(), idA, idB)
	if code != 0 {
		writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------- SSR 页面 /snapshots ----------

type snapRow struct {
	ID        int64
	SHA       string
	Short     string
	CreatedAt string
}

type snapshotsView struct {
	Snapshots   []snapRow
	DiffA       int64
	DiffB       int64
	DiffQueried bool
	Diff        []string
	Msg         string
	Err         string
}

func (s *Server) handleSnapshotsPage(w http.ResponseWriter, r *http.Request) {
	v := snapshotsView{Msg: r.URL.Query().Get("msg"), Err: r.URL.Query().Get("err")}
	if s.st == nil {
		s.render(w, r, "snapshots", "snapshots", "配置快照", v)
		return
	}
	if rows, err := s.st.LatestConfigSnapshots(r.Context(), 50); err == nil {
		for _, c := range rows {
			v.Snapshots = append(v.Snapshots, snapRow{
				ID: c.ID, SHA: c.SHA, Short: shortSHA(c.SHA), CreatedAt: c.CreatedAt,
			})
		}
	} else {
		v.Err = "读取快照失败：" + err.Error()
	}
	q := r.URL.Query()
	if q.Get("a") != "" && q.Get("b") != "" {
		idA, _ := strconv.ParseInt(q.Get("a"), 10, 64)
		idB, _ := strconv.ParseInt(q.Get("b"), 10, 64)
		v.DiffQueried = true
		v.DiffA, v.DiffB = idA, idB
		resp, code, msg := s.loadSnapshotDiff(r.Context(), idA, idB)
		if code != 0 {
			v.Err = msg
		} else {
			v.Diff = resp.Diff
		}
	}
	s.render(w, r, "snapshots", "snapshots", "配置快照", v)
}

func (s *Server) handleSnapshotCreatePage(w http.ResponseWriter, r *http.Request) {
	if s.st == nil || s.report == nil {
		http.Redirect(w, r, "/snapshots?err="+url.QueryEscape("服务未初始化"), http.StatusSeeOther)
		return
	}
	snap := s.collectSnapshot(r.Context())
	id, sha, err := s.report.SaveSnapshot(r.Context(), snap)
	if err != nil {
		http.Redirect(w, r, "/snapshots?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("已创建快照 #%d (%s)", id, shortSHA(sha))
	http.Redirect(w, r, "/snapshots?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
