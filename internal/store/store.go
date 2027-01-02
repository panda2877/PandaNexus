// Package store 封装中枢的 SQLite 访问（BR-05 的 media_item / strm_link / library_index_task）。
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Store 是 SQLite 单文件的薄封装。
type Store struct {
	db *sql.DB
}

// pragmas 是连接级 pragma 序列。
// 顺序敏感（V-5d）：busy_timeout 必须在 journal_mode 之前，任何可能等锁的语句都要先受 busy_timeout 保护。
// 注：SQLite 切换 journal_mode 时不走 busy handler（实测持写锁时仍是立刻 SQLITE_BUSY），
// 所以除顺序外还靠 execPragmaWith 的外层短重试兜底。
var pragmas = []string{
	"PRAGMA busy_timeout=5000;",
	"PRAGMA journal_mode=WAL;",
	"PRAGMA foreign_keys=ON;",
	"PRAGMA synchronous=NORMAL;",
}

// retryPolicy 是 pragma 遇 SQLite 锁冲突时的重试策略。
type retryPolicy struct {
	window    time.Duration // 总重试窗口
	baseDelay time.Duration // 首次重试间隔（每次 ×2）
	maxDelay  time.Duration // 间隔上限
}

// defaultPragmaRetry 是生产默认值：总窗口 5s、间隔 100ms 起翻倍、封顶 500ms。
var defaultPragmaRetry = retryPolicy{
	window:    5 * time.Second,
	baseDelay: 100 * time.Millisecond,
	maxDelay:  500 * time.Millisecond,
}

// Open 打开（或创建）SQLite 文件并设置连接级 pragma。
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// 单写者模型（T-2.3）：限制并发连接，避免 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	for _, p := range pragmas {
		if err := execPragma(context.Background(), db, p, defaultPragmaRetry); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

// execFunc 抽象单次语句执行，便于单测注入故障（生产即 db.ExecContext）。
type execFunc func(ctx context.Context, query string) error

// execPragma 在 db 上执行一条 pragma，遇 SQLite 锁冲突时按策略短重试。
func execPragma(ctx context.Context, db *sql.DB, p string, pol retryPolicy) error {
	return execPragmaWith(ctx, p, pol, func(c context.Context, q string) error {
		_, err := db.ExecContext(c, q)
		return err
	})
}

// execPragmaWith 执行 pragma 并在 SQLite 锁冲突（database is locked / SQLITE_BUSY / SQLITE_LOCKED）时重试：
// 总窗口 pol.window（默认 5s），间隔 pol.baseDelay 起 ×2、封顶 pol.maxDelay；
// 非锁错误立即返回；窗口耗尽后返回最后一次错误（保留 store: pragma %q 前缀，可诊断）。
// 每次尝试由 SQLite 自身 busy_timeout 兜住上限，循环不会无界等待。
func execPragmaWith(ctx context.Context, p string, pol retryPolicy, exec execFunc) error {
	deadline := time.Now().Add(pol.window)
	delay := pol.baseDelay
	attempts := 0
	var lastErr error
	for {
		attempts++
		err := exec(ctx, p)
		if err == nil {
			return nil
		}
		if !isSQLiteLockError(err) {
			return fmt.Errorf("store: pragma %q: %w", p, err)
		}
		lastErr = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := delay
		if wait <= 0 {
			wait = time.Millisecond
		}
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("store: pragma %q: %w (重试 %d 次后被取消: %v)", p, lastErr, attempts, ctx.Err())
		case <-timer.C:
		}
		if delay < pol.maxDelay {
			delay *= 2
			if delay > pol.maxDelay {
				delay = pol.maxDelay
			}
		}
	}
	return fmt.Errorf("store: pragma %q: %w (重试 %d 次、%s 窗口内仍被锁)", p, lastErr, attempts, pol.window)
}

// isSQLiteLockError 判断错误是否属 SQLite 锁竞争（可重试），而非语法/权限/IO 类错误。
func isSQLiteLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range []string{
		"database is locked", // SQLITE_BUSY
		"database table is locked",
		"SQLITE_BUSY",
		"SQLITE_LOCKED",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Migrate 幂等建表（含旧库补列）。
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	// 旧库补列（BR-5 方案 1+2：pickcode / mode / player_ua / multi_ua）。
	additions := []struct{ table, col, ddl string }{
		{"media_item", "p115_pickcode", "ALTER TABLE media_item ADD COLUMN p115_pickcode TEXT NOT NULL DEFAULT ''"},
		{"strm_link", "pickcode", "ALTER TABLE strm_link ADD COLUMN pickcode TEXT NOT NULL DEFAULT ''"},
		{"strm_link", "mode", "ALTER TABLE strm_link ADD COLUMN mode TEXT NOT NULL DEFAULT 'redirect'"},
		{"strm_link", "player_ua", "ALTER TABLE strm_link ADD COLUMN player_ua TEXT NOT NULL DEFAULT ''"},
		{"strm_link", "player_ua_hits", "ALTER TABLE strm_link ADD COLUMN player_ua_hits INTEGER NOT NULL DEFAULT 0"},
		{"strm_link", "multi_ua", "ALTER TABLE strm_link ADD COLUMN multi_ua INTEGER NOT NULL DEFAULT 0"},
		// BR-3 §5：未识别条目状态（open | resolved）。
		{"unmatched_item", "state", "ALTER TABLE unmatched_item ADD COLUMN state TEXT NOT NULL DEFAULT 'open'"},
		{"unmatched_item", "resolved_at", "ALTER TABLE unmatched_item ADD COLUMN resolved_at TEXT NOT NULL DEFAULT ''"},
		// BR-4.4：缺失记录按类型区分（旧库无 kind 列 → 补列；空值视为未知类型）。
		{"metadata_missing", "kind", "ALTER TABLE metadata_missing ADD COLUMN kind TEXT NOT NULL DEFAULT ''"},
		// BR-1 §8 采纳：旧库补列（adopted + 采纳后来源字段）。
		{"upstream_notice", "adopted", "ALTER TABLE upstream_notice ADD COLUMN adopted INTEGER NOT NULL DEFAULT 0"},
		{"upstream_notice", "adopted_name", "ALTER TABLE upstream_notice ADD COLUMN adopted_name TEXT NOT NULL DEFAULT ''"},
		{"upstream_notice", "adopted_kind", "ALTER TABLE upstream_notice ADD COLUMN adopted_kind TEXT NOT NULL DEFAULT ''"},
		{"upstream_notice", "adopted_url", "ALTER TABLE upstream_notice ADD COLUMN adopted_url TEXT NOT NULL DEFAULT ''"},
		{"upstream_notice", "adopted_at", "ALTER TABLE upstream_notice ADD COLUMN adopted_at TEXT NOT NULL DEFAULT ''"},
		// BR-10.7：锁定期间被拒绝的尝试标记 locked=1，不参与失败计数与锁定起点计算。
		{"login_log", "locked", "ALTER TABLE login_log ADD COLUMN locked INTEGER NOT NULL DEFAULT 0"},
	}
	for _, a := range additions {
		has, err := s.hasColumn(ctx, a.table, a.col)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := s.db.ExecContext(ctx, a.ddl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) hasColumn(ctx context.Context, table, col string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			typeName  string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typeName, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// MediaItem 是主干实体（architecture.md §4 最小字段集）。
type MediaItem struct {
	ID           int64
	Kind         string
	Title        string
	Year         int
	TMDBID       int64
	P115FileID   string
	P115Pickcode string
	P115Path     string
	StrmRelPath  string
	Category     string
	State        string
	FailureKind  string
}

// InsertMediaItem 插入条目并返回 id。
func (s *Store) InsertMediaItem(ctx context.Context, m MediaItem) (int64, error) {
	if m.State == "" {
		m.State = "待识别"
	}
	now := nowRFC3339()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO media_item (kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
                        strm_rel_path, category, state, failure_kind, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Kind, m.Title, m.Year, m.TMDBID, m.P115FileID, m.P115Pickcode, m.P115Path,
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
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item WHERE id = ?`, id).Scan(
		&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode, &m.P115Path,
		&m.StrmRelPath, &m.Category, &m.State, &m.FailureKind)
	if err != nil {
		return m, err
	}
	return m, nil
}

// GetMediaItemByPickcode 按 115 pickcode 查条目（302 换链端点的定位入口，BR-5 方案 1）。
func (s *Store) GetMediaItemByPickcode(ctx context.Context, pickcode string) (MediaItem, error) {
	var m MediaItem
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item WHERE p115_pickcode = ? AND p115_pickcode <> ''`, pickcode).Scan(
		&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode, &m.P115Path,
		&m.StrmRelPath, &m.Category, &m.State, &m.FailureKind)
	if err != nil {
		return m, err
	}
	return m, nil
}

// GetMediaItemByStrmRelPath 按 .strm 相对路径查条目。
// 用途：Emby 入口层拦截直接播放拉流时，拿 Emby item.Path 反查中枢条目（BR-5 §1）。
func (s *Store) GetMediaItemByStrmRelPath(ctx context.Context, rel string) (MediaItem, error) {
	var m MediaItem
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, title, year, tmdb_id, p115_file_id, p115_pickcode, p115_path,
       strm_rel_path, category, state, failure_kind
FROM media_item WHERE strm_rel_path = ? AND strm_rel_path <> ''`, rel).Scan(
		&m.ID, &m.Kind, &m.Title, &m.Year, &m.TMDBID, &m.P115FileID, &m.P115Pickcode, &m.P115Path,
		&m.StrmRelPath, &m.Category, &m.State, &m.FailureKind)
	if err != nil {
		return m, err
	}
	return m, nil
}

// UpdateMediaItemPickcode 回填条目的 115 pickcode。
func (s *Store) UpdateMediaItemPickcode(ctx context.Context, id int64, pickcode string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE media_item SET p115_pickcode = ?, updated_at = ? WHERE id = ?`,
		pickcode, nowRFC3339(), id)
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

// UpdateMediaItemState 更新条目状态与失效类型（状态机校验在 library 层，不在此处）。
func (s *Store) UpdateMediaItemState(ctx context.Context, id int64, state, failureKind string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE media_item SET state = ?, failure_kind = ?, updated_at = ? WHERE id = ?`,
		state, failureKind, nowRFC3339(), id)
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

// Link 是 strm_link 记录（BR-5 §10）。
type Link struct {
	MediaItemID  int64
	FileID       string
	Pickcode     string
	Mode         string // redirect（写中枢 302 换链地址）| direct（已按播放器 UA 回写直链）
	PlayerUA     string // 最近一次请求的播放器 UA
	PlayerUAHits int    // 同一 UA 连续命中次数（≥2 才回写直链）
	MultiUA      bool   // 观测到多个播放器 UA，禁止回写直链
	URL          string
	URLHash      string
	IssuedAt     string
	ExpiresAt    string
	RenewedAt    string
	CheckResult  string
	FailureKind  string
	RawError     string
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
	if l.Mode == "" {
		l.Mode = "redirect"
	}
	multiUA := 0
	if l.MultiUA {
		multiUA = 1
	}
	_ = multiUA
	var oldHash string
	err = s.db.QueryRowContext(ctx,
		`SELECT url_hash FROM strm_link WHERE media_item_id = ?`, l.MediaItemID).Scan(&oldHash)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = s.db.ExecContext(ctx, `
INSERT INTO strm_link (media_item_id, file_id, pickcode, mode, player_ua, player_ua_hits, multi_ua,
                       url, url_hash, issued_at, expires_at,
                       renewed_at, check_result, failure_kind, raw_error, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			l.MediaItemID, l.FileID, l.Pickcode, l.Mode, l.PlayerUA, l.PlayerUAHits, multiUA,
			l.URL, l.URLHash, l.IssuedAt, l.ExpiresAt,
			l.RenewedAt, l.CheckResult, l.FailureKind, l.RawError, now, now)
		return err == nil, err
	case err != nil:
		return false, err
	case oldHash == l.URLHash:
		_, err = s.db.ExecContext(ctx,
			`UPDATE strm_link
SET pickcode = ?, mode = ?, player_ua = ?, player_ua_hits = ?, multi_ua = ?, last_check_at = ?, check_result = ?, failure_kind = ?,
    raw_error = ?, expires_at = ?, updated_at = ?
WHERE media_item_id = ?`,
			l.Pickcode, l.Mode, l.PlayerUA, l.PlayerUAHits, multiUA, now, l.CheckResult, l.FailureKind,
			l.RawError, l.ExpiresAt, now, l.MediaItemID)
		return false, err
	default:
		_, err = s.db.ExecContext(ctx, `
UPDATE strm_link
SET file_id = ?, pickcode = ?, mode = ?, player_ua = ?, player_ua_hits = ?, multi_ua = ?, url = ?, url_hash = ?,
    issued_at = ?, expires_at = ?, renewed_at = ?, check_result = ?,
    failure_kind = ?, raw_error = ?, updated_at = ?
WHERE media_item_id = ?`,
			l.FileID, l.Pickcode, l.Mode, l.PlayerUA, l.PlayerUAHits, multiUA, l.URL, l.URLHash,
			l.IssuedAt, l.ExpiresAt, now, l.CheckResult, l.FailureKind, l.RawError, now, l.MediaItemID)
		return err == nil, err
	}
}

// GetStrmLink 读取直链记录；不存在时返回 sql.ErrNoRows。
func (s *Store) GetStrmLink(ctx context.Context, mediaItemID int64) (Link, error) {
	var l Link
	var multiUA int
	err := s.db.QueryRowContext(ctx, `
SELECT media_item_id, file_id, pickcode, mode, player_ua, player_ua_hits, multi_ua, url, url_hash, issued_at, expires_at,
       renewed_at, check_result, failure_kind, raw_error
FROM strm_link WHERE media_item_id = ?`, mediaItemID).Scan(
		&l.MediaItemID, &l.FileID, &l.Pickcode, &l.Mode, &l.PlayerUA, &l.PlayerUAHits, &multiUA, &l.URL, &l.URLHash,
		&l.IssuedAt, &l.ExpiresAt, &l.RenewedAt, &l.CheckResult, &l.FailureKind, &l.RawError)
	if err != nil {
		return l, err
	}
	l.MultiUA = multiUA != 0
	return l, nil
}

// ListStrmLinks 返回全部 strm_link（巡检用：到期续期扫描）。
func (s *Store) ListStrmLinks(ctx context.Context) ([]Link, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT media_item_id, file_id, pickcode, mode, player_ua, player_ua_hits, multi_ua, url, url_hash, issued_at, expires_at,
       renewed_at, check_result, failure_kind, raw_error
FROM strm_link ORDER BY media_item_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		var multiUA int
		if err := rows.Scan(
			&l.MediaItemID, &l.FileID, &l.Pickcode, &l.Mode, &l.PlayerUA, &l.PlayerUAHits, &multiUA, &l.URL, &l.URLHash,
			&l.IssuedAt, &l.ExpiresAt, &l.RenewedAt, &l.CheckResult, &l.FailureKind, &l.RawError); err != nil {
			return nil, err
		}
		l.MultiUA = multiUA != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListStrmLinksByMode 返回指定 mode 的 strm_link（按 media_item_id 升序）。
// 用于批量把 direct 模式条目重置回 redirect（BR-5 待办 #8）。
func (s *Store) ListStrmLinksByMode(ctx context.Context, mode string) ([]Link, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT media_item_id, file_id, pickcode, mode, player_ua, player_ua_hits, multi_ua, url, url_hash, issued_at, expires_at,
       renewed_at, check_result, failure_kind, raw_error
FROM strm_link WHERE mode = ? ORDER BY media_item_id`, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		var multiUA int
		if err := rows.Scan(
			&l.MediaItemID, &l.FileID, &l.Pickcode, &l.Mode, &l.PlayerUA, &l.PlayerUAHits, &multiUA, &l.URL, &l.URLHash,
			&l.IssuedAt, &l.ExpiresAt, &l.RenewedAt, &l.CheckResult, &l.FailureKind, &l.RawError); err != nil {
			return nil, err
		}
		l.MultiUA = multiUA != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

// LinkPatrolRow 是巡检抽检用的 strm_link 快照（含最近检测时间，用于样本轮转）。
type LinkPatrolRow struct {
	MediaItemID int64
	Pickcode    string
	Mode        string
	PlayerUA    string
	URL         string
	ExpiresAt   string
	CheckResult string
	LastCheckAt string
}

// ListLinksForPatrol 取本轮抽检样本：按 last_check_at 升序（从未检测过的最前），最多 limit 条。
// 用于 BR-R1「只对样本或临近到期条目做探测，禁止全库高频 HEAD」。
func (s *Store) ListLinksForPatrol(ctx context.Context, limit int) ([]LinkPatrolRow, error) {
	if limit <= 0 {
		limit = 1
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT media_item_id, pickcode, mode, player_ua, url, expires_at, check_result, COALESCE(last_check_at, '')
FROM strm_link ORDER BY COALESCE(last_check_at, '') ASC, media_item_id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LinkPatrolRow
	for rows.Next() {
		var r LinkPatrolRow
		if err := rows.Scan(&r.MediaItemID, &r.Pickcode, &r.Mode, &r.PlayerUA, &r.URL, &r.ExpiresAt, &r.CheckResult, &r.LastCheckAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateStrmLinkCheck 记录一次直链检测结果（last_check_at / check_result / failure_kind / raw_error）。
// 只写 strm_link，不改 media_item.state（失效分类不自动改条目状态，状态迁移走 library 显式方法）。
func (s *Store) UpdateStrmLinkCheck(ctx context.Context, mediaItemID int64, checkResult, failureKind, rawError string) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE strm_link
SET last_check_at = ?, check_result = ?, failure_kind = ?, raw_error = ?, updated_at = ?
WHERE media_item_id = ?`,
		nowRFC3339(), checkResult, failureKind, rawError, nowRFC3339(), mediaItemID)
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

// LibraryIndexTask 是 library_index_task 记录（BR-5 §7.2 / §10）。
type LibraryIndexTask struct {
	ID             int64
	MediaItemID    int64
	OrganizeTaskID int64
	IdemKey        string
	State          string // pending | running | done | failed
	Error          string
	ElapsedMs      int64
}

// IndexTaskIdemKey 生成入库任务幂等键：<media_item_id>:<组织任务id>（BR-5 §7.2）。
func IndexTaskIdemKey(mediaItemID, organizeTaskID int64) string {
	return fmt.Sprintf("%d:%d", mediaItemID, organizeTaskID)
}

// UpsertLibraryIndexTask 按 idem_key 幂等写入入库任务：
// 重复触发只更新同一行（state/error/elapsed_ms/updated_at），不新增行。
// 返回任务 id 与是否新建（created）。
func (s *Store) UpsertLibraryIndexTask(ctx context.Context, t LibraryIndexTask) (id int64, created bool, err error) {
	if t.State == "" {
		t.State = "pending"
	}
	if t.IdemKey == "" {
		if t.MediaItemID == 0 {
			return 0, false, errors.New("store: MediaItemID 不能为空")
		}
		t.IdemKey = IndexTaskIdemKey(t.MediaItemID, t.OrganizeTaskID)
	}
	now := nowRFC3339()
	var existID int64
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM library_index_task WHERE idem_key = ?`, t.IdemKey).Scan(&existID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := s.db.ExecContext(ctx, `
INSERT INTO library_index_task (media_item_id, organize_task_id, idem_key, state, error, elapsed_ms, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			t.MediaItemID, t.OrganizeTaskID, t.IdemKey, t.State, t.Error, t.ElapsedMs, now, now)
		if err != nil {
			return 0, false, err
		}
		id, err = res.LastInsertId()
		return id, err == nil, err
	case err != nil:
		return 0, false, err
	default:
		_, err = s.db.ExecContext(ctx, `
UPDATE library_index_task SET state = ?, error = ?, elapsed_ms = ?, updated_at = ? WHERE id = ?`,
			t.State, t.Error, t.ElapsedMs, now, existID)
		return existID, false, err
	}
}

// GetLibraryIndexTaskByIdem 按幂等键读取入库任务；不存在时返回 sql.ErrNoRows。
func (s *Store) GetLibraryIndexTaskByIdem(ctx context.Context, idemKey string) (LibraryIndexTask, error) {
	var t LibraryIndexTask
	err := s.db.QueryRowContext(ctx, `
SELECT id, media_item_id, organize_task_id, idem_key, state, error, elapsed_ms
FROM library_index_task WHERE idem_key = ?`, idemKey).Scan(
		&t.ID, &t.MediaItemID, &t.OrganizeTaskID, &t.IdemKey, &t.State, &t.Error, &t.ElapsedMs)
	if err != nil {
		return t, err
	}
	return t, nil
}

// CountLibraryIndexTasks 返回入库任务总行数（测试幂等不新增行 / 演示核对用）。
func (s *Store) CountLibraryIndexTasks(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_index_task`).Scan(&n)
	return n, err
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
