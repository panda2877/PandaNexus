// playback_drill.go 是 BR-5 §12 比例证据（BR-A5 / BR-A9）所需的只读查询：
//   - 已入库集合的链路快照（基线扫描 / 降级演练的取样来源）；
//   - 报告幂等落库前的存在性检查。
//
// 约束：查询返回的 strm_link.url 视同凭据，只允许在探测进程内使用，
// 不得写入报告、日志或任何对外响应（BR-R5）。
package store

import (
	"context"
)

// IndexedLinkRow 是一条已入库条目及其链路快照（LEFT JOIN：没有 strm_link 也会返回，HasLink=false）。
type IndexedLinkRow struct {
	MediaItemID int64
	Title       string
	StrmRelPath string
	Pickcode    string
	Mode        string
	PlayerUA    string
	URL         string // 直链/换链地址：视同凭据，绝不进日志/报告
	ExpiresAt   string
	CheckResult string
	LastCheckAt string
	HasLink     bool
}

// ListIndexedLinks 列出已入库（state=已入库）条目的链路快照。
//
// limit > 0 时按「上次检测时间最旧优先」取样（从未检测过的最前），与巡检抽检口径一致；
// limit <= 0 时返回全量（按 media_item.id 升序）。全量只应在演练/基线扫描时使用，
// 且调用方必须经 ratelimit 节流（BR-R1：禁止全库高频）。
func (s *Store) ListIndexedLinks(ctx context.Context, state string, limit int) ([]IndexedLinkRow, error) {
	if state == "" {
		state = "已入库"
	}
	order := "ORDER BY m.id ASC"
	args := []any{state}
	if limit > 0 {
		order = "ORDER BY COALESCE(l.last_check_at, '') ASC, m.id ASC LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.title, m.strm_rel_path,
       COALESCE(l.pickcode, ''), COALESCE(l.mode, ''), COALESCE(l.player_ua, ''),
       COALESCE(l.url, ''), COALESCE(l.expires_at, ''), COALESCE(l.check_result, ''),
       COALESCE(l.last_check_at, ''),
       CASE WHEN l.media_item_id IS NULL THEN 0 ELSE 1 END
FROM media_item m
LEFT JOIN strm_link l ON l.media_item_id = m.id
WHERE m.state = ?
`+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IndexedLinkRow{}
	for rows.Next() {
		var r IndexedLinkRow
		var has int
		if err := rows.Scan(
			&r.MediaItemID, &r.Title, &r.StrmRelPath,
			&r.Pickcode, &r.Mode, &r.PlayerUA,
			&r.URL, &r.ExpiresAt, &r.CheckResult,
			&r.LastCheckAt, &has); err != nil {
			return nil, err
		}
		r.HasLink = has != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReportExists 判断指定 id 的报告是否已落库（证据报告幂等落库用）。
func (s *Store) ReportExists(ctx context.Context, id string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM report WHERE id = ?`, id).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}
