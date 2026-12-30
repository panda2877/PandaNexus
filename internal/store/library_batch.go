// library_batch.go BR-5 W-13：批量入库（index-batch）与存量补录所需的条目查询。
//
// 口径：批量入库只取「已刮削 + 已有 pickcode + 已有 .strm 相对路径」的条目。
// 没有 pickcode 的条目必须排除——library.Index 在缺 pickcode 时会退化成取 115 直链
// （UA 绑定、会过期、还要续期），批量下会打出上百次取链，且写出的 .strm 很快失效。
package store

import (
	"context"
)

// readyToIndexCond 是「可批量入库」的筛选条件（列表与计数共用，避免口径漂移）。
const readyToIndexCond = `state = '已刮削' AND p115_pickcode <> '' AND strm_rel_path <> ''`

// ListItemsReadyToIndex 返回可批量入库的条目（已刮削 + 有 pickcode + 有 .strm 相对路径）。
// 按 id 升序返回（等得最久的先入库）；limit <= 0 表示不限。
func (s *Store) ListItemsReadyToIndex(ctx context.Context, limit int) ([]MediaItem, error) {
	q := `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item
WHERE ` + readyToIndexCond + " ORDER BY id ASC"
	args := []any{}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MediaItem{}
	for rows.Next() {
		var m MediaItem
		if err := rows.Scan(&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode,
			&m.P115Path, &m.StrmRelPath, &m.Category, &m.State, &m.FailureKind); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountItemsReadyToIndex 统计可批量入库的条目总数（不受 limit 影响，用于汇报候选规模）。
func (s *Store) CountItemsReadyToIndex(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM media_item WHERE `+readyToIndexCond).Scan(&n)
	return n, err
}

// CountScrapedItemsMissingPickcode 统计「已刮削但没有 pickcode」的条目数。
// 批量入库要跳过它们，并提示先跑 backfill-pickcode 补录 pickcode。
func (s *Store) CountScrapedItemsMissingPickcode(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM media_item WHERE state = '已刮削' AND p115_pickcode = ''`).Scan(&n)
	return n, err
}

// CountScrapedItemsMissingStrmPath 统计「已刮削且有 pickcode、但没有 .strm 相对路径」的条目数。
// 这类条目还没落整理路径，入库写不出 .strm，只能等整理补齐路径。
func (s *Store) CountScrapedItemsMissingStrmPath(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM media_item
WHERE state = '已刮削' AND p115_pickcode <> '' AND strm_rel_path = ''`).Scan(&n)
	return n, err
}
