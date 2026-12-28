package store

import (
	"context"
)

// ---------- BR-3 分类规则（organize_rule） ----------

// OrganizeRuleRecord 是 organize_rule 表的一行。
type OrganizeRuleRecord struct {
	ID       int64
	Seq      int
	Name     string
	WhenJSON string
	Target   string
	Enabled  bool
}

// ListOrganizeRules 按匹配顺序返回全部规则。
func (s *Store) ListOrganizeRules(ctx context.Context) ([]OrganizeRuleRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, seq, name, when_json, target, enabled FROM organize_rule ORDER BY seq ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrganizeRuleRecord
	for rows.Next() {
		var r OrganizeRuleRecord
		var en int
		if err := rows.Scan(&r.ID, &r.Seq, &r.Name, &r.WhenJSON, &r.Target, &en); err != nil {
			return nil, err
		}
		r.Enabled = en != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceOrganizeRules 全量替换规则表（事务内先删后插），seq 按传入顺序写入。
func (s *Store) ReplaceOrganizeRules(ctx context.Context, recs []OrganizeRuleRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM organize_rule`); err != nil {
		return err
	}
	now := nowRFC3339()
	for i, r := range recs {
		en := 0
		if r.Enabled {
			en = 1
		}
		when := r.WhenJSON
		if when == "" {
			when = "{}"
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO organize_rule (seq, name, when_json, target, enabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`, i, r.Name, when, r.Target, en, now, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountOrganizeRules 返回规则条数（用于判断是否需要播种默认规则）。
func (s *Store) CountOrganizeRules(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM organize_rule`).Scan(&n)
	return n, err
}

// ---------- BR-3 整理任务 / 未识别 / 媒体条目查询 ----------

// ListOrganizeTasks 按创建时间倒序返回整理任务（limit<=0 取 50）。
func (s *Store) ListOrganizeTasks(ctx context.Context, limit int) ([]OrganizeTask, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, media_item_id, src_path, target_path, state, reason, tmdb_id, elapsed_ms, created_at, updated_at
FROM organize_task ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrganizeTask
	for rows.Next() {
		var t OrganizeTask
		if err := rows.Scan(&t.ID, &t.MediaItemID, &t.SrcPath, &t.TargetPath, &t.State, &t.Reason, &t.TMDBID, &t.ElapsedMS, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListUnmatchedItems 返回未识别条目；onlyOpen=true 只返回 state='open' 的。
func (s *Store) ListUnmatchedItems(ctx context.Context, onlyOpen bool, limit int) ([]UnmatchedItem, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT id, media_item_id, src_path, file_name, parsed_json, reason, state, resolved_at, created_at
FROM unmatched_item`
	if onlyOpen {
		q += ` WHERE state = 'open'`
	}
	q += ` ORDER BY id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnmatchedItem
	for rows.Next() {
		var u UnmatchedItem
		if err := rows.Scan(&u.ID, &u.MediaItemID, &u.SrcPath, &u.FileName, &u.ParsedJSON, &u.Reason, &u.State, &u.ResolvedAt, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetUnmatchedItem 按 id 取未识别条目。
func (s *Store) GetUnmatchedItem(ctx context.Context, id int64) (UnmatchedItem, error) {
	var u UnmatchedItem
	err := s.db.QueryRowContext(ctx, `
SELECT id, media_item_id, src_path, file_name, parsed_json, reason, state, resolved_at, created_at
FROM unmatched_item WHERE id = ?`, id).
		Scan(&u.ID, &u.MediaItemID, &u.SrcPath, &u.FileName, &u.ParsedJSON, &u.Reason, &u.State, &u.ResolvedAt, &u.CreatedAt)
	return u, err
}

// ResolveUnmatchedItem 把未识别条目标记为已解决（重匹配成功）。
func (s *Store) ResolveUnmatchedItem(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE unmatched_item SET state = 'resolved', resolved_at = ? WHERE id = ?`,
		nowRFC3339(), id)
	return err
}

// CountUnmatchedOpen 返回仍处于 open 状态的未识别条数。
func (s *Store) CountUnmatchedOpen(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unmatched_item WHERE state = 'open'`).Scan(&n)
	return n, err
}

// GetMediaItemByP115Path 按源路径查找媒体条目（用于待整理目录扫描去重）。
func (s *Store) GetMediaItemByP115Path(ctx context.Context, p115Path string) (MediaItem, error) {
	var m MediaItem
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item WHERE p115_path = ? LIMIT 1`, p115Path).Scan(
		&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode, &m.P115Path,
		&m.StrmRelPath, &m.Category, &m.State, &m.FailureKind)
	return m, err
}

// UpdateMediaItemP115Path 整理移动后更新媒体条目的源路径（供后续关联 BR-4/BR-5）。
func (s *Store) UpdateMediaItemP115Path(ctx context.Context, id int64, p115Path string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media_item SET p115_path = ?, updated_at = ? WHERE id = ?`,
		p115Path, nowRFC3339(), id)
	return err
}

// ListMediaItemCategories 返回已有媒体条目上出现过的分类（非空去重排序）。
func (s *Store) ListMediaItemCategories(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT category FROM media_item WHERE category <> '' ORDER BY category`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountMediaItemsByState 按 state 统计媒体条目数。
func (s *Store) CountMediaItemsByState(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM media_item GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// CountOrganizeTasksByState 按 state 统计整理任务数。
func (s *Store) CountOrganizeTasksByState(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM organize_task GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}
