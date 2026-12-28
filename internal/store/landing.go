package store

import (
	"context"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"time"
)

// LandingRecord 是入库历史记录（BR-1.4 需求细化 §7.2）。
type LandingRecord struct {
	ID        int64
	At        string
	Title     string
	Source    string // 来源名；手动粘贴记为 "手动粘贴"
	PanType   string
	Landing   string // transfer | offline | display
	TaskID    int64
	State     string // created | running | done | failed | recorded
	Reason    string
	RawURL    string
	InfoHash  string
	CreatedAt string
	UpdatedAt string
}

// landingSchema 是 landing_record 的建表语句（幂等，旧库首次使用自动补建）。
const landingSchema = `
CREATE TABLE IF NOT EXISTS landing_record (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    at         TEXT    NOT NULL DEFAULT '',
    title      TEXT    NOT NULL DEFAULT '',
    source     TEXT    NOT NULL DEFAULT '',
    pan_type   TEXT    NOT NULL DEFAULT '',
    landing    TEXT    NOT NULL DEFAULT '',
    task_id    INTEGER NOT NULL DEFAULT 0,
    state      TEXT    NOT NULL DEFAULT '',
    reason     TEXT    NOT NULL DEFAULT '',
    raw_url    TEXT    NOT NULL DEFAULT '',
    info_hash  TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL DEFAULT '',
    updated_at TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_landing_record_at ON landing_record(at DESC);
CREATE INDEX IF NOT EXISTS idx_landing_record_infohash ON landing_record(info_hash);
CREATE INDEX IF NOT EXISTS idx_landing_record_url ON landing_record(raw_url);
`

func (s *Store) ensureLandingSchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, landingSchema)
	return err
}

// InsertLandingRecord 写入一条入库历史。
func (s *Store) InsertLandingRecord(ctx context.Context, r LandingRecord) (int64, error) {
	if err := s.ensureLandingSchema(ctx); err != nil {
		return 0, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if strings.TrimSpace(r.At) == "" {
		r.At = now
	}
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	if r.UpdatedAt == "" {
		r.UpdatedAt = now
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO landing_record (at, title, source, pan_type, landing, task_id, state, reason, raw_url, info_hash, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.At, r.Title, r.Source, r.PanType, r.Landing, r.TaskID, r.State, r.Reason,
		r.RawURL, normalizeInfoHash(r.InfoHash), r.CreatedAt, r.UpdatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateLandingRecordState 按任务 ID 更新入库历史状态与原因。
func (s *Store) UpdateLandingRecordState(ctx context.Context, taskID int64, state, reason string) error {
	if err := s.ensureLandingSchema(ctx); err != nil {
		return err
	}
	if taskID == 0 {
		return errors.New("store: task_id 不能为空")
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE landing_record SET state = ?, reason = ?, updated_at = ? WHERE task_id = ?`,
		state, reason, time.Now().UTC().Format(time.RFC3339Nano), taskID)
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

// ListLandingRecords 按时间倒序列出入库历史。
func (s *Store) ListLandingRecords(ctx context.Context, limit int) ([]LandingRecord, error) {
	if err := s.ensureLandingSchema(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, at, title, source, pan_type, landing, task_id, state, reason, raw_url, info_hash, created_at, updated_at
FROM landing_record ORDER BY at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LandingRecord
	for rows.Next() {
		var r LandingRecord
		if err := rows.Scan(
			&r.ID, &r.At, &r.Title, &r.Source, &r.PanType, &r.Landing, &r.TaskID,
			&r.State, &r.Reason, &r.RawURL, &r.InfoHash, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HasLandedURL 判断链接（归一化 URL 或 infohash）是否已成功转存/离线过（资源级「已在库」）。
func (s *Store) HasLandedURL(ctx context.Context, shareURL, infoHash string) (bool, error) {
	if err := s.ensureLandingSchema(ctx); err != nil {
		return false, err
	}
	norm, derivedHash := normalizeLandingURL(shareURL)
	ih := normalizeInfoHash(infoHash)
	if ih == "" {
		ih = derivedHash
	}
	if norm == "" && ih == "" {
		return false, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT raw_url, info_hash FROM landing_record WHERE state = 'done'`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var rawURL, rowHash string
		if err := rows.Scan(&rawURL, &rowHash); err != nil {
			return false, err
		}
		rn, rh := normalizeLandingURL(rawURL)
		ri := normalizeInfoHash(rowHash)
		if ri == "" {
			ri = rh
		}
		if ih != "" && ri != "" && ih == ri {
			return true, nil
		}
		if norm != "" && rn != "" && norm == rn {
			return true, nil
		}
	}
	return false, rows.Err()
}

// CountLibraryItemsByTitle 返回媒体库中同片名（+年份，year 为 0 表示不限）的已入库条目数（片名级「已在库」）。
func (s *Store) CountLibraryItemsByTitle(ctx context.Context, title string, year int) (int, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM media_item WHERE state = '已入库' AND title = ? AND (? = 0 OR year = ?)`,
		title, year, year).Scan(&n)
	return n, err
}

// normalizeLandingURL 归一化分享链接 / 磁力链接用于资源级「已在库」比对：
//   - 磁力：抽取 urn:btih 并归一化为 `magnet:btih:<hex>`，解析不到时按小写原文；
//   - URL：host 小写去 www、去 fragment、去提取码参数与尾部斜杠；
//   - 末尾附带「提取码：xxxx」文本时只取链接部分。
func normalizeLandingURL(raw string) (norm string, infohash string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if idx := strings.LastIndex(raw, "提取码"); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "magnet:") {
		ih := magnetInfoHash(raw)
		if ih != "" {
			return "magnet:btih:" + ih, ih
		}
		return low, ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(raw, "/")), ""
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	u.Fragment = ""
	q := u.Query()
	for _, k := range []string{"password", "pwd", "passcode", "extractcode"} {
		q.Del(k)
	}
	u.RawQuery = q.Encode()
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.ToLower(u.String()), ""
}

// magnetInfoHash 从磁力链接抽取 infohash（支持 40 位 hex 与 32 位 base32，归一为小写 hex）。
func magnetInfoHash(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(low, "magnet:") {
		return ""
	}
	qidx := strings.Index(raw, "?")
	if qidx < 0 {
		return ""
	}
	q, err := url.ParseQuery(raw[qidx+1:])
	if err != nil {
		return ""
	}
	for _, key := range []string{"xt", "xt.1"} {
		for _, v := range q[key] {
			lv := strings.ToLower(strings.TrimSpace(v))
			if strings.HasPrefix(lv, "urn:btih:") {
				return normalizeInfoHash(lv[len("urn:btih:"):])
			}
		}
	}
	return ""
}

// normalizeInfoHash 把 infohash 归一为小写 hex（32 位 base32 自动转 40 位 hex）；无法识别时返回小写原文。
func normalizeInfoHash(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if len(h) == 40 {
		if _, err := hex.DecodeString(h); err == nil {
			return strings.ToLower(h)
		}
	}
	if len(h) == 32 {
		if b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(h)); err == nil && len(b) == 20 {
			return hex.EncodeToString(b)
		}
	}
	return strings.ToLower(h)
}
