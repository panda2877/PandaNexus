// library_prewarm.go 是 BR-5.8 方案 A「入库后起播探测预热」的存量条目查询。
//
// 预热只对「已入库 + 有 .strm 相对路径」的条目有意义：Emby 只对真实存在的 .strm 建条目，
// 扫库后条目才有 Id 可调 PlaybackInfo。降级/失效条目不该预热（可能 403/404，白探一次）。
package store

import "context"

// PrewarmTarget 是预热探测需要的条目标识。
type PrewarmTarget struct {
	ID           int64
	P115Pickcode string
	StrmRelPath  string
}

// ListIndexedItemsForPrewarm 按 id 升序返回「已入库且 strm_rel_path 非空」的条目，
// limit <= 0 表示不限。用于 `pandanexus emby --action prewarm` 对存量条目录做一次性预热。
func (s *Store) ListIndexedItemsForPrewarm(ctx context.Context, limit int) ([]PrewarmTarget, error) {
	q := `SELECT id, p115_pickcode, strm_rel_path FROM media_item
WHERE state = '已入库' AND strm_rel_path <> '' ORDER BY id`
	var args []any
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PrewarmTarget{}
	for rows.Next() {
		var t PrewarmTarget
		if err := rows.Scan(&t.ID, &t.P115Pickcode, &t.StrmRelPath); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
