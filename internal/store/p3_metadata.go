package store

import (
	"context"
	"database/sql"
	"strings"
)

// ===== BR-4 刮削：查询与统计（配合 p3.go 的写入方法） =====

// MetadataMissingRecord 是一条缺失元数据记录（附条目标题，便于界面展示）。
// MissingKind 是缺失类型（BR-4.4：区分源断供与网络故障），Kind 是条目的媒体类型（movie/series）。
type MetadataMissingRecord struct {
	ID          int64
	MediaItemID int64
	Title       string
	Kind        string
	Year        int
	MissingKind string
	Reason      string
	CreatedAt   string
}

// ListMetadataTasks 按时间倒序返回刮削任务（limit<=0 取 50）。
func (s *Store) ListMetadataTasks(ctx context.Context, limit int) ([]MetadataTask, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, media_item_id, tmdb_id, kind, lang, state, reason, elapsed_ms, created_at, updated_at
FROM metadata_task ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetadataTask
	for rows.Next() {
		var t MetadataTask
		if err := rows.Scan(&t.ID, &t.MediaItemID, &t.TMDBID, &t.Kind, &t.Lang, &t.State,
			&t.Reason, &t.ElapsedMS, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetLatestMetadataTaskByItem 返回条目最近一次刮削任务。
func (s *Store) GetLatestMetadataTaskByItem(ctx context.Context, mediaItemID int64) (MetadataTask, error) {
	var t MetadataTask
	err := s.db.QueryRowContext(ctx, `
SELECT id, media_item_id, tmdb_id, kind, lang, state, reason, elapsed_ms, created_at, updated_at
FROM metadata_task WHERE media_item_id = ? ORDER BY id DESC LIMIT 1`, mediaItemID).Scan(
		&t.ID, &t.MediaItemID, &t.TMDBID, &t.Kind, &t.Lang, &t.State,
		&t.Reason, &t.ElapsedMS, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

// ListMetadataMissing 返回缺失元数据记录（附条目标题）。
func (s *Store) ListMetadataMissing(ctx context.Context, limit int) ([]MetadataMissingRecord, error) {
	return s.ListMetadataMissingByKind(ctx, "", limit)
}

// ListMetadataMissingByKind 按缺失类型过滤记录（kind 为空返回全部）。
// 过滤的是 metadata_missing.kind（缺失类型），不是条目的媒体类型。
func (s *Store) ListMetadataMissingByKind(ctx context.Context, kind string, limit int) ([]MetadataMissingRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `
SELECT m.id, m.media_item_id, COALESCE(i.title, ''), COALESCE(i.kind, ''), COALESCE(i.year, 0),
       m.kind, m.reason, m.created_at
FROM metadata_missing m LEFT JOIN media_item i ON i.id = m.media_item_id`
	var args []any
	if k := strings.TrimSpace(kind); k != "" {
		q += " WHERE m.kind = ?"
		args = append(args, k)
	}
	q += " ORDER BY m.id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetadataMissingRecord
	for rows.Next() {
		var m MetadataMissingRecord
		if err := rows.Scan(&m.ID, &m.MediaItemID, &m.Title, &m.Kind, &m.Year, &m.MissingKind, &m.Reason, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountMetadataMissingByKind 统计指定缺失类型的记录数（kind 为空统计全部）。
func (s *Store) CountMetadataMissingByKind(ctx context.Context, kind string) (int, error) {
	var n int
	var err error
	if k := strings.TrimSpace(kind); k != "" {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_missing WHERE kind = ?`, k).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_missing`).Scan(&n)
	}
	return n, err
}

// MissingKindCounts 返回各缺失类型的记录数（键固定四类，未出现的类型为 0）。
// 旧库遗留的空 kind（以及任何非法值）统一计入 unknown，保证分布口径稳定。
func (s *Store) MissingKindCounts(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	for _, k := range MissingKinds() {
		out[k] = 0
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT CASE WHEN kind IN ('not_found', 'fetch_error', 'write_error') THEN kind ELSE 'unknown' END AS k,
       COUNT(*)
FROM metadata_missing
GROUP BY CASE WHEN kind IN ('not_found', 'fetch_error', 'write_error') THEN kind ELSE 'unknown' END`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return out, err
		}
		out[k] += n
	}
	return out, rows.Err()
}

// ClearMetadataMissing 清除某条目的缺失记录（刮削成功后调用）。
func (s *Store) ClearMetadataMissing(ctx context.Context, mediaItemID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM metadata_missing WHERE media_item_id = ?`, mediaItemID)
	return err
}

// ListLockedFieldRecords 返回条目的锁定字段明细（含人工值与原始值对照）。
func (s *Store) ListLockedFieldRecords(ctx context.Context, mediaItemID int64) ([]LockedField, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT media_item_id, field, value, source, original_value, locked_at, created_at, updated_at
FROM metadata_locked_field WHERE media_item_id = ? ORDER BY field`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LockedField
	for rows.Next() {
		var f LockedField
		if err := rows.Scan(&f.MediaItemID, &f.Field, &f.Value, &f.Source, &f.OriginalValue,
			&f.LockedAt, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountLockedFields 返回锁定字段总数。
func (s *Store) CountLockedFields(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_locked_field`).Scan(&n)
	return n, err
}

// LockedFieldsByItem 返回全部条目的锁定字段（itemID → field → value），供列表页一次性展示。
func (s *Store) LockedFieldsByItem(ctx context.Context) (map[int64]map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT media_item_id, field, value FROM metadata_locked_field`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]map[string]string{}
	for rows.Next() {
		var id int64
		var field, value string
		if err := rows.Scan(&id, &field, &value); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[string]string{}
		}
		out[id][field] = value
	}
	return out, rows.Err()
}

// CountMediaItemsInStates 统计处于指定状态的媒体条目数（BR-4 命中率分母：已进入刮削阶段的条目）。
func (s *Store) CountMediaItemsInStates(ctx context.Context, states ...string) (int, error) {
	if len(states) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(states))
	args := make([]any, len(states))
	for i, st := range states {
		placeholders[i] = "?"
		args[i] = st
	}
	q := `SELECT COUNT(*) FROM media_item WHERE state IN (` + strings.Join(placeholders, ",") + `)`
	var n int
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// ScrapeOutcome 返回「最新一次刮削成功」的条目数（BR-A4 命中率分子）。
func (s *Store) ScrapeOutcome(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM (
  SELECT media_item_id, state FROM metadata_task m
  WHERE id = (SELECT MAX(id) FROM metadata_task WHERE media_item_id = m.media_item_id)
) WHERE state = 'done'`).Scan(&n)
	return n, err
}

// ScrapeSummary 汇总命中来源与耗时（BR-4 §8）：总次数、命中次数、平均耗时。
// 注意：AVG 返回 REAL，必须 CAST 成 INTEGER 才能扫进 int64，否则整行扫描报错、统计恒为 0。
func (s *Store) ScrapeSummary(ctx context.Context) (total int, hits int, avgElapsedMS int64, err error) {
	row := s.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(hit), 0), CAST(COALESCE(AVG(elapsed_ms), 0) AS INTEGER) FROM scrape_stat`)
	err = row.Scan(&total, &hits, &avgElapsedMS)
	return
}

// ListMediaItemsForScrape 返回可刮削的媒体条目（已有 tmdb_id，状态在已整理/已刮削/已入库）。
func (s *Store) ListMediaItemsForScrape(ctx context.Context, limit int) ([]MediaItem, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item
WHERE tmdb_id > 0 AND state IN ('已整理', '已刮削', '已入库')
ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaItem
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

// UpdateMediaItemStrmRelPath 回填条目的 .strm 相对路径（BR-3 整理完成后写，供 BR-4/BR-5 定位目录）。
func (s *Store) UpdateMediaItemStrmRelPath(ctx context.Context, id int64, rel string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE media_item SET strm_rel_path = ?, updated_at = ? WHERE id = ?`,
		rel, nowRFC3339(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
