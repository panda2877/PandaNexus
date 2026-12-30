// library_view.go BR-5.6 / BR-5.7 / BR-5.4 的库视图查询：
// 聚合统计（总数、分类分布、状态分布、最近新增）、按名称搜索条目、链路检测结果分布与失效条目列表。
//
// 口径：数据从 DB 读，不实时扫盘（docs/tech/br-05-library-playback.md §8）。
// 约束：视图刻意不含 strm_link.url —— 115 直链视同凭据（BR-R5），不入视图、不出接口。
package store

import (
	"context"
	"strings"
)

// strm_link.mode：.strm 里到底放了什么（与 internal/library 同名常量，这里不引包避免循环依赖）。
const (
	LinkModeRedirect = "redirect" // 中枢 302 换链地址
	LinkModeDirect   = "direct"   // 已按播放器 UA 回写的 115 直链
)

// strm_link.check_result 的取值（空串 = 尚未检测）。
const (
	LinkCheckOK              = "ok"
	LinkCheckLinkInvalid     = "link_invalid"
	LinkCheckResourceDeleted = "resource_deleted"
	LinkCheckUnknown         = "unknown"
)

// CategoryUnclassified 是空分类的归组键。
const CategoryUnclassified = "未分类"

// LibraryItemView 是库视图的一行：条目 + 链路状态 + 元数据状态。
type LibraryItemView struct {
	ID          int64
	Kind        string
	Title       string
	Year        int
	TMDBID      int64
	Category    string
	State       string
	P115Path    string
	StrmRelPath string
	CreatedAt   string
	Pickcode    string
	Mode        string
	CheckResult string
	ExpiresAt   string
	Writeback   bool
	MetaState   string
	MetaReason  string
}

// RecentMediaItem 是最近入库的条目（条目本体 + created_at）。
type RecentMediaItem struct {
	MediaItem
	CreatedAt string
}

// LinkHealthSummary 是链路健康汇总：失效比例的分母只算「检测过」的链路（check_result 非空）。
type LinkHealthSummary struct {
	Total   int            // 已检测链路数（check_result 非空）——失效比例的分母
	Counts  map[string]int // 按 check_result 分组（含空串组 = 尚未检测）
	Invalid int            // link_invalid + resource_deleted
	Ratio   float64        // Invalid / Total（Total 为 0 时为 0）
}

// CountMediaItemsTotal 返回媒体条目总数。
func (s *Store) CountMediaItemsTotal(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_item`).Scan(&n)
	return n, err
}

// CountMediaItemsByCategory 按分类统计条目数（空分类归到「未分类」）。
func (s *Store) CountMediaItemsByCategory(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT category, COUNT(*) FROM media_item GROUP BY category`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var cat string
		var n int
		if err := rows.Scan(&cat, &n); err != nil {
			return nil, err
		}
		if strings.TrimSpace(cat) == "" {
			cat = CategoryUnclassified
		}
		out[cat] += n
	}
	return out, rows.Err()
}

// ListRecentMediaItems 按 created_at 倒序返回最近入库的条目。
func (s *Store) ListRecentMediaItems(ctx context.Context, limit int) ([]RecentMediaItem, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind, created_at
FROM media_item ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RecentMediaItem{}
	for rows.Next() {
		var m RecentMediaItem
		if err := rows.Scan(&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode,
			&m.P115Path, &m.StrmRelPath, &m.Category, &m.State, &m.FailureKind, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMediaItems 按标题模糊匹配条目（LIKE 参数化），带出链路状态与最近一次元数据任务状态。
// 关键词为空时返回空列表（不报错）。
func (s *Store) SearchMediaItems(ctx context.Context, keyword string, limit int) ([]LibraryItemView, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return []LibraryItemView{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	like := "%" + escapeLike(kw) + "%"
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.kind, m.title, m.year, m.tmdb_id, m.category, m.state, m.p115_path, m.strm_rel_path,
       m.created_at, m.p115_pickcode,
       COALESCE(l.mode, ''), COALESCE(l.check_result, ''), COALESCE(l.expires_at, ''),
       COALESCE(t.state, ''), COALESCE(t.reason, '')
FROM media_item m
LEFT JOIN strm_link l ON l.media_item_id = m.id
LEFT JOIN metadata_task t ON t.id = (SELECT MAX(id) FROM metadata_task WHERE media_item_id = m.id)
WHERE m.title LIKE ? ESCAPE '\'
ORDER BY m.id DESC LIMIT ?`, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryItemView{}
	for rows.Next() {
		v, err := scanLibraryItemView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// CountStrmLinksByCheckResult 按检测结果统计链路条数（空串也算一组 = 尚未检测）。
func (s *Store) CountStrmLinksByCheckResult(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT check_result, COUNT(*) FROM strm_link GROUP BY check_result`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var res string
		var n int
		if err := rows.Scan(&res, &n); err != nil {
			return nil, err
		}
		out[res] += n
	}
	return out, rows.Err()
}

// ListStrmLinksByCheckResult 返回指定检测结果的链路条目（带出 media_item 与元数据状态）。
func (s *Store) ListStrmLinksByCheckResult(ctx context.Context, result string, limit int) ([]LibraryItemView, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.kind, m.title, m.year, m.tmdb_id, m.category, m.state, m.p115_path, m.strm_rel_path,
       m.created_at, m.p115_pickcode,
       COALESCE(l.mode, ''), l.check_result, COALESCE(l.expires_at, ''),
       COALESCE(t.state, ''), COALESCE(t.reason, '')
FROM strm_link l
JOIN media_item m ON m.id = l.media_item_id
LEFT JOIN metadata_task t ON t.id = (SELECT MAX(id) FROM metadata_task WHERE media_item_id = m.id)
WHERE l.check_result = ?
ORDER BY m.id DESC LIMIT ?`, result, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryItemView{}
	for rows.Next() {
		v, err := scanLibraryItemView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SummarizeStrmLinkHealth 汇总链路失效比例（分母 = 检测过的链路数）。
func (s *Store) SummarizeStrmLinkHealth(ctx context.Context) (LinkHealthSummary, error) {
	counts, err := s.CountStrmLinksByCheckResult(ctx)
	if err != nil {
		return LinkHealthSummary{}, err
	}
	sum := LinkHealthSummary{Counts: counts}
	for res, n := range counts {
		if res == "" {
			continue
		}
		sum.Total += n
	}
	sum.Invalid = counts[LinkCheckLinkInvalid] + counts[LinkCheckResourceDeleted]
	if sum.Total > 0 {
		sum.Ratio = float64(sum.Invalid) / float64(sum.Total)
	}
	return sum, nil
}

// scanLibraryItemView 扫一行库视图（列顺序由调用方 SQL 固定）。
func scanLibraryItemView(sc interface{ Scan(dest ...any) error }) (LibraryItemView, error) {
	var v LibraryItemView
	err := sc.Scan(&v.ID, &v.Kind, &v.Title, &v.Year, &v.TMDBID, &v.Category, &v.State,
		&v.P115Path, &v.StrmRelPath, &v.CreatedAt, &v.Pickcode,
		&v.Mode, &v.CheckResult, &v.ExpiresAt, &v.MetaState, &v.MetaReason)
	if err != nil {
		return v, err
	}
	v.Writeback = v.Mode == LinkModeDirect
	return v, nil
}

// escapeLike 转义 LIKE 通配符（配合 ESCAPE '\' 使用，避免用户关键词里的 % 变成通配）。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
