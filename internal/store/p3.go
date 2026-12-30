package store

import (
	"context"
	"database/sql"
)

// ===== BR-3 整理：organize_task / unmatched_item =====

// OrganizeTask 是整理任务（BR-3 §7/§8）。
type OrganizeTask struct {
	ID          int64
	MediaItemID int64
	SrcPath     string
	TargetPath  string
	State       string // pending|parsing|matching|moving|done|unmatched|failed
	Reason      string
	TMDBID      int64
	ElapsedMS   int64
	CreatedAt   string
	UpdatedAt   string
}

func (s *Store) InsertOrganizeTask(ctx context.Context, t OrganizeTask) (int64, error) {
	if t.State == "" {
		t.State = "pending"
	}
	now := nowRFC3339()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO organize_task (media_item_id, src_path, target_path, state, reason, tmdb_id, elapsed_ms, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.MediaItemID, t.SrcPath, t.TargetPath, t.State, t.Reason, t.TMDBID, t.ElapsedMS, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdateOrganizeTask(ctx context.Context, t OrganizeTask) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE organize_task SET target_path = ?, state = ?, reason = ?, tmdb_id = ?, elapsed_ms = ?, updated_at = ?
WHERE id = ?`, t.TargetPath, t.State, t.Reason, t.TMDBID, t.ElapsedMS, nowRFC3339(), t.ID)
	return err
}

func (s *Store) GetLatestOrganizeTaskBySrc(ctx context.Context, srcPath string) (OrganizeTask, error) {
	var t OrganizeTask
	err := s.db.QueryRowContext(ctx, `
SELECT id, media_item_id, src_path, target_path, state, reason, tmdb_id, elapsed_ms, created_at, updated_at
FROM organize_task WHERE src_path = ? ORDER BY id DESC LIMIT 1`, srcPath).Scan(
		&t.ID, &t.MediaItemID, &t.SrcPath, &t.TargetPath, &t.State, &t.Reason, &t.TMDBID, &t.ElapsedMS, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return t, err
	}
	return t, nil
}

// UnmatchedItem 是未识别条目（BR-3 §5/§8）。
type UnmatchedItem struct {
	ID          int64
	MediaItemID int64
	SrcPath     string
	FileName    string
	ParsedJSON  string
	Reason      string
	State       string // open | resolved
	ResolvedAt  string
	CreatedAt   string
}

// InsertUnmatchedItem 幂等写入（同一 src_path 不重复插入；再次未识别时重置为 open）。
func (s *Store) InsertUnmatchedItem(ctx context.Context, u UnmatchedItem) (int64, error) {
	now := nowRFC3339()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO unmatched_item (media_item_id, src_path, file_name, parsed_json, reason, state, resolved_at, created_at)
VALUES (?, ?, ?, ?, ?, 'open', '', ?)
ON CONFLICT(src_path) DO UPDATE SET
  media_item_id=excluded.media_item_id, file_name=excluded.file_name,
  parsed_json=excluded.parsed_json, reason=excluded.reason, state='open', resolved_at=''`,
		u.MediaItemID, u.SrcPath, u.FileName, u.ParsedJSON, u.Reason, now)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, `SELECT id FROM unmatched_item WHERE src_path = ?`, u.SrcPath).Scan(&id)
	return id, err
}

func (s *Store) CountUnmatchedItems(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unmatched_item`).Scan(&n)
	return n, err
}

// ===== BR-4 刮削：metadata_task / metadata_locked_field / metadata_missing / scrape_stat =====

// MetadataTask 是刮削任务（BR-4 §9）。
type MetadataTask struct {
	ID          int64
	MediaItemID int64
	TMDBID      int64
	Kind        string
	Lang        string
	State       string // pending|done|missing|failed|suspended_network
	Reason      string
	ElapsedMS   int64
	CreatedAt   string
	UpdatedAt   string
}

func (s *Store) InsertMetadataTask(ctx context.Context, t MetadataTask) (int64, error) {
	if t.State == "" {
		t.State = "pending"
	}
	now := nowRFC3339()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO metadata_task (media_item_id, tmdb_id, kind, lang, state, reason, elapsed_ms, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.MediaItemID, t.TMDBID, t.Kind, t.Lang, t.State, t.Reason, t.ElapsedMS, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdateMetadataTask(ctx context.Context, t MetadataTask) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE metadata_task SET lang = ?, state = ?, reason = ?, elapsed_ms = ?, updated_at = ? WHERE id = ?`,
		t.Lang, t.State, t.Reason, t.ElapsedMS, nowRFC3339(), t.ID)
	return err
}

// LockedField 是字段级锁定（BR-4 §7）。
type LockedField struct {
	MediaItemID   int64
	Field         string
	Value         string
	Source        string // manual
	OriginalValue string
	LockedAt      string
	CreatedAt     string
	UpdatedAt     string
}

// UpsertLockedField 写入/更新字段级锁定（同条目同字段唯一）。
func (s *Store) UpsertLockedField(ctx context.Context, f LockedField) error {
	if f.Source == "" {
		f.Source = "manual"
	}
	now := nowRFC3339()
	if f.LockedAt == "" {
		f.LockedAt = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO metadata_locked_field (media_item_id, field, value, source, original_value, locked_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(media_item_id, field) DO UPDATE SET
  value = excluded.value, source = excluded.source, original_value = excluded.original_value,
  locked_at = excluded.locked_at, updated_at = excluded.updated_at`,
		f.MediaItemID, f.Field, f.Value, f.Source, f.OriginalValue, f.LockedAt, now, now)
	return err
}

// ListLockedFields 返回条目已锁定字段（field → value）。
func (s *Store) ListLockedFields(ctx context.Context, mediaItemID int64) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT field, value FROM metadata_locked_field WHERE media_item_id = ?`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// KillLockedField 解除某个字段的锁定（人工取消覆盖后恢复自动刷新）。
func (s *Store) DeleteLockedField(ctx context.Context, mediaItemID int64, field string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM metadata_locked_field WHERE media_item_id = ? AND field = ?`, mediaItemID, field)
	return err
}

// ===== BR-4.4 缺失元数据的类型（区分「网络故障导致的缺失」与「TMDB 真断供」）=====

// 缺失类型取值域：
//   - not_found：TMDB 未命中（源真断供，可作为断供证据）
//   - fetch_error：取数/网络失败（我们出网或上游异常，不等于源断供）
//   - write_error：落盘失败（元数据拿到了但没写下去）
//   - unknown：兜底（旧库历史记录或无法归类的情形）
const (
	MissingKindNotFound   = "not_found"
	MissingKindFetchError = "fetch_error"
	MissingKindWriteError = "write_error"
	MissingKindUnknown    = "unknown"
)

// MissingKinds 返回全部缺失类型（页面下拉与统计口径的固定顺序）。
func MissingKinds() []string {
	return []string{MissingKindNotFound, MissingKindFetchError, MissingKindWriteError, MissingKindUnknown}
}

// ValidMissingKind 判断 kind 是否属于合法取值域（空值不合法，需显式给 unknown）。
func ValidMissingKind(kind string) bool {
	switch kind {
	case MissingKindNotFound, MissingKindFetchError, MissingKindWriteError, MissingKindUnknown:
		return true
	}
	return false
}

// NormalizeMissingKind 把任意输入归一到合法取值域（空值/非法值 → unknown）。
func NormalizeMissingKind(kind string) string {
	if ValidMissingKind(kind) {
		return kind
	}
	return MissingKindUnknown
}

// InsertMetadataMissing 记录缺失元数据（幂等：同条目同原因不重复插入）。
// kind 标明缺失类型（BR-4.4）：not_found / fetch_error / write_error / unknown；
// 空值或非法值统一归为 unknown，避免出现无法归类的脏类型。
func (s *Store) InsertMetadataMissing(ctx context.Context, mediaItemID int64, reason, kind string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO metadata_missing (media_item_id, kind, reason, created_at) VALUES (?, ?, ?, ?)`,
		mediaItemID, NormalizeMissingKind(kind), reason, nowRFC3339())
	return err
}

func (s *Store) CountMetadataMissing(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_missing`).Scan(&n)
	return n, err
}

// InsertScrapeStat 记录命中来源与耗时（BR-4 §8）。
func (s *Store) InsertScrapeStat(ctx context.Context, mediaItemID int64, endpoint, lang string, hit bool, elapsedMS int64) error {
	h := 0
	if hit {
		h = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO scrape_stat (media_item_id, source, endpoint, lang, hit, elapsed_ms, created_at)
VALUES (?, 'tmdb', ?, ?, ?, ?, ?)`, mediaItemID, endpoint, lang, h, elapsedMS, nowRFC3339())
	return err
}

// UpdateMediaItemMeta 更新条目的识别结果与分类（BR-3：待识别→已识别 / 已识别→已整理）。
func (s *Store) UpdateMediaItemMeta(ctx context.Context, id int64, kind, title string, year int, tmdbID int64, category string) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE media_item SET kind = ?, title = ?, year = ?, tmdb_id = ?, category = ?, updated_at = ?
WHERE id = ?`, kind, title, year, tmdbID, category, nowRFC3339(), id)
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
