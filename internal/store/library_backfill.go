package store

import (
	"context"
)

// BackfillCandidate 是待回填 pickcode 的条目：条目 id + 115 侧路径信息。
//
// TargetPath 取自该条目最新一条 done 状态的整理任务（organize_task.target_path）——
// 它是**中枢侧规范路径**（目录已按分类规则落地，但文件名是中枢的规范名）。
// SrcPath 是同一任务的源路径（organize_task.src_path）——它的文件名才是
// **115 上的真实文件名**（BR-3 只规范目录与中枢侧命名，115 侧文件保留原名）。
// 两者都要：目录取 TargetPath，文件名优先 TargetPath 的规范名，回退 SrcPath 的原始名。
type BackfillCandidate struct {
	MediaItemID int64
	Title       string
	TargetPath  string
	SrcPath     string
}

// ListMediaItemsMissingPickcode 返回缺 pickcode、且已有整理目标路径的条目（按条目 id 升序）。
//
// 只返回 p115_pickcode 为空的条目；target_path 取该条目最新一条 done 的整理任务，
// 没有 done 任务或 target_path 为空的条目不返回（无法按「目录 + 文件名」精确匹配）。
// limit<=0 表示不限条数。
func (s *Store) ListMediaItemsMissingPickcode(ctx context.Context, limit int) ([]BackfillCandidate, error) {
	q := `
SELECT m.id, m.title, COALESCE(ot.target_path, ''), COALESCE(ot.src_path, '')
FROM media_item m
LEFT JOIN organize_task ot ON ot.id = (
    SELECT o2.id FROM organize_task o2
    WHERE o2.media_item_id = m.id AND o2.state = 'done' AND o2.target_path <> ''
    ORDER BY o2.id DESC LIMIT 1
)
WHERE m.p115_pickcode = '' AND COALESCE(ot.target_path, '') <> ''
ORDER BY m.id`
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
	var out []BackfillCandidate
	for rows.Next() {
		var c BackfillCandidate
		if err := rows.Scan(&c.MediaItemID, &c.Title, &c.TargetPath, &c.SrcPath); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateMediaItemPickcodeAndFileID 回填条目的 pickcode 与 115 file id。
//
// 只在条目当前没有 pickcode 时写入（并发安全：另一个进程已回填则不覆盖）。
// 返回受影响行数（0 = 条目已存在 pickcode，调用方应计为跳过）。
// p115_file_id 已有别的条目占用时保留原值（唯一索引约束），不影响 pickcode 写入。
// 不改条目状态与失效类型。
func (s *Store) UpdateMediaItemPickcodeAndFileID(ctx context.Context, id int64, pickcode, fileID string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE media_item SET p115_pickcode = ?,
   p115_file_id = CASE WHEN ? <> '' AND NOT EXISTS (
       SELECT 1 FROM media_item m2 WHERE m2.p115_file_id = ? AND m2.id <> media_item.id
   ) THEN ? ELSE p115_file_id END,
   updated_at = ?
WHERE id = ? AND p115_pickcode = ''`,
		pickcode, fileID, fileID, fileID, nowRFC3339(), id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
