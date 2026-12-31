// metadata_web.go BR-4 元数据刮削 SSR 页面（/metadata）与表单提交处理。
package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"pandanexus/internal/metadata"
	"pandanexus/internal/store"
)

// metadataItemView 是条目 + 刮削状态的页面视图。
type metadataItemView struct {
	ID          int64
	Title       string
	Year        int
	Kind        string
	TMDBID      int64
	State       string
	StrmRelPath string
	TaskState   string
	TaskReason  string
	TaskLang    string
	TaskElapsed int64
	Locks       map[string]string
}

// metadataMissingKindOption 是缺失类型的下拉项（值 + 中文标签 + 当前数量）。
type metadataMissingKindOption struct {
	Value string
	Label string
	Count int
}

// metadataMissingView 是缺失记录的行视图（补上中文类型标签，便于页面直接展示）。
type metadataMissingView struct {
	store.MetadataMissingRecord
	KindLabel string
}

// metadataView 是 /metadata 页面的视图数据。
type metadataView struct {
	Msg        string
	Err        string
	Enabled    bool
	Ov         metadata.Overview
	Items      []metadataItemView
	Missing    []metadataMissingView
	Tasks      []store.MetadataTask
	FieldNames []string
	// MissingKind 是当前按类型过滤的取值（空 = 全部）。
	MissingKind string
	// MissingKindOptions 是类型下拉的候选项（附各类型数量）。
	MissingKindOptions []metadataMissingKindOption
	// MissingTotal 是缺失记录总数（下拉「全部」项展示）。
	MissingTotal int
	// HitRatePct 是命中率的百分数数值（如 85.5 表示 85.5%），供 SSR 直接格式化。
	HitRatePct float64
}

// missingKindLabels 是缺失类型的中文标签（页面展示用）。
var missingKindLabels = map[string]string{
	store.MissingKindNotFound:   "未命中",
	store.MissingKindFetchError: "取数失败",
	store.MissingKindWriteError: "落盘失败",
	store.MissingKindUnknown:    "未知",
}

// missingKindLabel 返回缺失类型的中文标签（未知/空类型统一显示「未知」）。
func missingKindLabel(kind string) string {
	if label, ok := missingKindLabels[kind]; ok {
		return label
	}
	return missingKindLabels[store.MissingKindUnknown]
}

// metadataViewFor 构造页面视图。
func (s *Server) metadataViewFor(r *http.Request) metadataView {
	ctx := r.Context()
	q := r.URL.Query()
	v := metadataView{
		Msg:        q.Get("msg"),
		Err:        q.Get("err"),
		Enabled:    s.Metadata() != nil,
		FieldNames: metadata.FieldNames(),
		Items:      []metadataItemView{},
		Missing:    []metadataMissingView{},
		Tasks:      []store.MetadataTask{},
	}
	// 缺失类型过滤（?kind=）：非法值退回「全部」，并给出提示。
	kind := strings.TrimSpace(q.Get("kind"))
	if kind != "" && !store.ValidMissingKind(kind) {
		if v.Err == "" {
			v.Err = "缺失类型参数非法：" + kind
		}
		kind = ""
	}
	v.MissingKind = kind
	if s.Metadata() != nil {
		ov, err := s.Metadata().Overview(ctx)
		if err != nil && v.Err == "" {
			v.Err = "概览加载失败: " + err.Error()
		}
		v.Ov = ov
		v.HitRatePct = ov.HitRate * 100
	} else if s.st != nil {
		if n, err := s.st.CountMetadataMissing(ctx); err == nil {
			v.Ov.MissingCount = n
		}
	}
	if s.st != nil {
		if items, err := s.metadataItems(ctx, 50); err == nil {
			v.Items = items
		} else if v.Err == "" {
			v.Err = "条目加载失败: " + err.Error()
		}
		// 缺失记录：按类型过滤 + 补中文标签 + 统计各类型数量。
		if counts, err := s.st.MissingKindCounts(ctx); err == nil {
			for _, k := range store.MissingKinds() {
				v.MissingKindOptions = append(v.MissingKindOptions, metadataMissingKindOption{
					Value: k, Label: missingKindLabel(k), Count: counts[k],
				})
			}
		}
		if n, err := s.st.CountMetadataMissing(ctx); err == nil {
			v.MissingTotal = n
		}
		if rows, err := s.st.ListMetadataMissingByKind(ctx, kind, 30); err == nil {
			for _, m := range rows {
				v.Missing = append(v.Missing, metadataMissingView{
					MetadataMissingRecord: m,
					KindLabel:             missingKindLabel(m.MissingKind),
				})
			}
		}
		if tasks, err := s.st.ListMetadataTasks(ctx, 30); err == nil {
			v.Tasks = tasks
		}
	}
	return v
}

// GET /metadata
func (s *Server) handleMetadataPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "metadata", "metadata", "刮削", s.metadataViewFor(r))
}

// redirectMetadata 重定向回 /metadata 并带提示。
func redirectMetadata(w http.ResponseWriter, r *http.Request, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	loc := "/metadata"
	if enc := q.Encode(); enc != "" {
		loc += "?" + enc
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// POST /metadata/scrape —— 单条立即重刮。
func (s *Server) handleMetadataScrapePage(w http.ResponseWriter, r *http.Request) {
	svc := s.Metadata()
	if svc == nil {
		redirectMetadata(w, r, "", "刮削服务未启动（缺少 TMDB API Key）")
		return
	}
	_ = r.ParseForm()
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("media_item_id")), 10, 64)
	if err != nil || id <= 0 {
		redirectMetadata(w, r, "", "缺少有效的 media_item_id")
		return
	}
	req, err := s.metadataRequestFor(r.Context(), id)
	if err != nil {
		redirectMetadata(w, r, "", err.Error())
		return
	}
	res, err := svc.Scrape(r.Context(), req)
	if err != nil {
		redirectMetadata(w, r, "", "刮削失败: "+err.Error())
		return
	}
	switch res.State {
	case metadata.StateDone:
		redirectMetadata(w, r, fmt.Sprintf("刮削完成：写入 %d 个文件（%v）", len(res.Written), res.Written), "")
	case metadata.StateMissing:
		redirectMetadata(w, r, "", "TMDB 未命中，已标记为缺失元数据")
	case metadata.StateSuspendedNetwork:
		redirectMetadata(w, r, "", "出网不可达：队列已挂起，恢复后自动续跑")
	default:
		redirectMetadata(w, r, "", "刮削失败: "+res.Reason)
	}
}

// POST /metadata/scrape-all —— 全部入队。
func (s *Server) handleMetadataScrapeAllPage(w http.ResponseWriter, r *http.Request) {
	svc := s.Metadata()
	if svc == nil {
		redirectMetadata(w, r, "", "刮削服务未启动（缺少 TMDB API Key）")
		return
	}
	limit := s.cfg.Metadata.BatchLimit
	if limit <= 0 {
		limit = 200
	}
	items, err := s.st.ListMediaItemsForScrape(r.Context(), limit)
	if err != nil {
		redirectMetadata(w, r, "", "读取条目失败: "+err.Error())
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
	redirectMetadata(w, r, fmt.Sprintf("已入队 %d 个条目（串行执行）", queued), "")
}

// POST /metadata/lock —— 写入字段级锁定并可选重刮。
func (s *Server) handleMetadataLockPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("media_item_id")), 10, 64)
	if err != nil || id <= 0 {
		redirectMetadata(w, r, "", "缺少有效的 media_item_id")
		return
	}
	field := strings.TrimSpace(r.FormValue("field"))
	if !metadata.ValidField(field) {
		redirectMetadata(w, r, "", "字段不可锁定")
		return
	}
	value := strings.TrimSpace(r.FormValue("value"))
	if value == "" {
		redirectMetadata(w, r, "", "锁定值不能为空")
		return
	}
	if err := s.st.UpsertLockedField(r.Context(), store.LockedField{
		MediaItemID: id, Field: field, Value: value, Source: "manual",
	}); err != nil {
		redirectMetadata(w, r, "", "写入锁定失败: "+err.Error())
		return
	}
	msg := fmt.Sprintf("已锁定字段 %s = %s", field, value)
	if svc := s.Metadata(); svc != nil {
		if req, rerr := s.metadataRequestFor(r.Context(), id); rerr == nil {
			if res, serr := svc.Scrape(r.Context(), req); serr == nil && res.State == metadata.StateDone {
				msg += "；已按锁定值重新落地"
			}
		}
	}
	redirectMetadata(w, r, msg, "")
}

// POST /metadata/unlock —— 解除字段级锁定。
func (s *Server) handleMetadataUnlockPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("media_item_id")), 10, 64)
	if err != nil || id <= 0 {
		redirectMetadata(w, r, "", "缺少有效的 media_item_id")
		return
	}
	field := strings.TrimSpace(r.FormValue("field"))
	if field == "" {
		redirectMetadata(w, r, "", "缺少 field")
		return
	}
	if err := s.st.DeleteLockedField(r.Context(), id, field); err != nil {
		redirectMetadata(w, r, "", "解锁失败: "+err.Error())
		return
	}
	redirectMetadata(w, r, fmt.Sprintf("已解除字段 %s 的锁定（下次重刮恢复自动值）", field), "")
}
