// Package store 封装中枢的 SQLite 访问（BR-05 的 media_item / strm_link / library_index_task）。
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Store 是 SQLite 单文件的薄封装。
type Store struct {
	db *sql.DB
}

// Open 打开（或创建）SQLite 文件并设置连接级 pragma。
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// 单写者模型（T-2.3）：限制并发连接，避免 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	for _, p := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
	} {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: pragma %q: %w", p, err)
		}
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Migrate 幂等建表。
func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, schemaSQL)
	return err
}

// MediaItem 是主干实体（architecture.md §4 最小字段集）。
type MediaItem struct {
	ID          int64
	Kind        string
	Title       string
	Year        int
	TMDBID      int64
	P115FileID  string
	P115Path    string
	StrmRelPath string
	Category    string
	State       string
	FailureKind string
}

// InsertMediaItem 插入条目并返回 id。
func (s *Store) InsertMediaItem(ctx context.Context, m MediaItem) (int64, error) {
	if m.State == "" {
		m.State = "待识别"
	}
	now := nowRFC3339()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO media_item (kind, title, year, tmdb_id, p115_file_id, p115_path,
                        strm_rel_path, category, state, failure_kind, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Kind, m.Title, m.Year, m.TMDBID, m.P115FileID, m.P115Path,
		m.StrmRelPath, m.Category, m.State, m.FailureKind, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetMediaItem 读取单个条目。
func (s *Store) GetMediaItem(ctx context.Context, id int64) (MediaItem, error) {
	var m MediaItem
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item WHERE id = ?`, id).Scan(
		&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Path,
		&m.StrmRelPath, &m.Category, &m.State, &m.FailureKind)
	if err != nil {
		return m, err
	}
	return m, nil
}

// Link 是 strm_link 记录（BR-5 §10）。
type Link struct {
	MediaItemID int64
	FileID      string
	URL         string
	URLHash     string
	IssuedAt    string
	ExpiresAt   string
	RenewedAt   string
	CheckResult string
	FailureKind string
	RawError    string
}

// UpsertStrmLink 写入/更新直链记录。url_hash 相同则视为未变化（幂等，返回 changed=false）。
func (s *Store) UpsertStrmLink(ctx context.Context, l Link) (changed bool, err error) {
	if l.MediaItemID == 0 {
		return false, errors.New("store: MediaItemID 不能为空")
	}
	now := nowRFC3339()
	if l.IssuedAt == "" {
		l.IssuedAt = now
	}
	var oldHash string
	err = s.db.QueryRowContext(ctx,
		`SELECT url_hash FROM strm_link WHERE media_item_id = ?`, l.MediaItemID).Scan(&oldHash)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = s.db.ExecContext(ctx, `
INSERT INTO strm_link (media_item_id, file_id, url, url_hash, issued_at, expires_at,
                       renewed_at, check_result, failure_kind, raw_error, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			l.MediaItemID, l.FileID, l.URL, l.URLHash, l.IssuedAt, l.ExpiresAt,
			l.RenewedAt, l.CheckResult, l.FailureKind, l.RawError, now, now)
		return err == nil, err
	case err != nil:
		return false, err
	case oldHash == l.URLHash:
		_, err = s.db.ExecContext(ctx,
			`UPDATE strm_link SET last_check_at = ?, check_result = ?, updated_at = ? WHERE media_item_id = ?`,
			now, l.CheckResult, now, l.MediaItemID)
		return false, err
	default:
		_, err = s.db.ExecContext(ctx, `
UPDATE strm_link
SET file_id = ?, url = ?, url_hash = ?, issued_at = ?, expires_at = ?,
    renewed_at = ?, check_result = ?, failure_kind = ?, raw_error = ?, updated_at = ?
WHERE media_item_id = ?`,
			l.FileID, l.URL, l.URLHash, l.IssuedAt, l.ExpiresAt,
			now, l.CheckResult, l.FailureKind, l.RawError, now, l.MediaItemID)
		return err == nil, err
	}
}

// GetStrmLink 读取直链记录；不存在时返回 sql.ErrNoRows。
func (s *Store) GetStrmLink(ctx context.Context, mediaItemID int64) (Link, error) {
	var l Link
	err := s.db.QueryRowContext(ctx, `
SELECT media_item_id, file_id, url, url_hash, issued_at, expires_at,
       renewed_at, check_result, failure_kind, raw_error
FROM strm_link WHERE media_item_id = ?`, mediaItemID).Scan(
		&l.MediaItemID, &l.FileID, &l.URL, &l.URLHash, &l.IssuedAt, &l.ExpiresAt,
		&l.RenewedAt, &l.CheckResult, &l.FailureKind, &l.RawError)
	if err != nil {
		return l, err
	}
	return l, nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
