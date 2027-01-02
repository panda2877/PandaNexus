package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// ---------- BR-1 资源发现 ----------

type Source struct {
	Name         string
	Kind         string
	Priority     int
	Tags         string
	Enabled      bool
	Status       string
	FailCount    int
	EmptyStreak  int
	Hint         string // 非持久化：空结果连续 >=3 时提示 "empty_streak"
	LastOKAt     string
	LastError    string
	BackoffUntil string
	AutoDisabled bool   // 因后台探活持续失效被自动停用（区别于手动停用）
	FailedSince  string // 本轮连续失败首次发生时间（成功一次即清空），非持久化完成前为空
}

// SourceState 是来源运行期健康快照（BR-1 §4）。
type SourceState struct {
	Name         string
	Enabled      bool
	Health       string
	FailCount    int
	EmptyStreak  int
	Hint         string // 非持久化：空结果连续 >=3 时提示 "empty_streak"
	LastOKAt     string
	LastError    string
	BackoffUntil string
}

var br1SchemaEnsured sync.Map
var br1SchemaMu sync.Mutex

// ensureBR1Schema 对已存在的老库懒增列（只增列，不删改旧数据）。
func (s *Store) ensureBR1Schema(ctx context.Context) {
	if _, ok := br1SchemaEnsured.Load(s); ok {
		return
	}
	br1SchemaMu.Lock()
	defer br1SchemaMu.Unlock()
	if _, ok := br1SchemaEnsured.Load(s); ok {
		return
	}
	if ok, err := s.hasColumn(ctx, "source", "empty_streak"); err == nil && !ok {
		_, _ = s.db.ExecContext(ctx, "ALTER TABLE source ADD COLUMN empty_streak INTEGER NOT NULL DEFAULT 0")
	}
	if ok, err := s.hasColumn(ctx, "source", "auto_disabled"); err == nil && !ok {
		_, _ = s.db.ExecContext(ctx, "ALTER TABLE source ADD COLUMN auto_disabled INTEGER NOT NULL DEFAULT 0")
	}
	if ok, err := s.hasColumn(ctx, "source", "failed_since"); err == nil && !ok {
		_, _ = s.db.ExecContext(ctx, "ALTER TABLE source ADD COLUMN failed_since TEXT NOT NULL DEFAULT ''")
	}
	br1SchemaEnsured.Store(s, true)
}

func (s *Store) UpsertSource(ctx context.Context, src Source) error {
	s.ensureBR1Schema(ctx)
	now := nowRFC()
	enabled := 0
	if src.Enabled {
		enabled = 1
	}
	if src.Status == "" {
		src.Status = "ok"
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO source (name, kind, priority, tags, enabled, status, fail_count, last_ok_at, last_error, backoff_until, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  kind=excluded.kind, priority=excluded.priority, tags=excluded.tags, enabled=excluded.enabled, updated_at=excluded.updated_at`,
		src.Name, src.Kind, src.Priority, src.Tags, enabled, src.Status, src.FailCount, src.LastOKAt, src.LastError, src.BackoffUntil, now, now)
	return err
}

// RecordSourceResult 记录一次来源调用结果，返回更新后的来源状态。
// 业务规则（BR-1.5）：单次失败 degraded，连续 3 次 failed，成功一次恢复 ok。
func (s *Store) RecordSourceResult(ctx context.Context, name string, ok bool, errText string, failThreshold int) (Source, error) {
	s.ensureBR1Schema(ctx)
	if failThreshold <= 0 {
		failThreshold = 3
	}
	now := time.Now().UTC()
	src, err := s.GetSource(ctx, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			src = Source{Name: name, Kind: "site", Enabled: true, Status: "ok"}
		} else {
			return Source{}, err
		}
	}
	if ok {
		src.Status = "ok"
		src.FailCount = 0
		src.LastOKAt = now.Format(time.RFC3339)
		src.LastError = ""
		src.BackoffUntil = ""
		src.FailedSince = ""
	} else {
		src.FailCount++
		if src.FailedSince == "" {
			src.FailedSince = now.Format(time.RFC3339)
		}
		src.LastError = errText
		if src.FailCount >= failThreshold {
			src.Status = "failed"
		} else {
			src.Status = "degraded"
		}
		// 指数退避，最长 15 分钟
		backoff := time.Duration(1<<min(src.FailCount-1, 4)) * 30 * time.Second
		if backoff > 15*time.Minute {
			backoff = 15 * time.Minute
		}
		src.BackoffUntil = now.Add(backoff).Format(time.RFC3339)
	}
	enabled := 0
	if src.Enabled {
		enabled = 1
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO source (name, kind, priority, tags, enabled, status, fail_count, last_ok_at, last_error, backoff_until, failed_since, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  status=excluded.status, fail_count=excluded.fail_count, last_ok_at=excluded.last_ok_at,
  last_error=excluded.last_error, backoff_until=excluded.backoff_until, failed_since=excluded.failed_since, updated_at=excluded.updated_at`,
		src.Name, src.Kind, src.Priority, src.Tags, enabled, src.Status, src.FailCount, src.LastOKAt, src.LastError, src.BackoffUntil, src.FailedSince, now.Format(time.RFC3339), now.Format(time.RFC3339))
	if err != nil {
		return Source{}, err
	}
	return src, nil
}

func (s *Store) GetSource(ctx context.Context, name string) (Source, error) {
	s.ensureBR1Schema(ctx)
	row := s.db.QueryRowContext(ctx, `SELECT name, kind, priority, tags, enabled, status, fail_count, empty_streak, last_ok_at, last_error, backoff_until, auto_disabled, failed_since FROM source WHERE name = ?`, name)
	return scanSource(row)
}

func (s *Store) ListSources(ctx context.Context) ([]Source, error) {
	s.ensureBR1Schema(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT name, kind, priority, tags, enabled, status, fail_count, empty_streak, last_ok_at, last_error, backoff_until, auto_disabled, failed_since FROM source ORDER BY priority DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s *Store) SetSourceEnabled(ctx context.Context, name string, enabled bool) error {
	s.ensureBR1Schema(ctx)
	v := 0
	if enabled {
		v = 1
	}
	// 手动启停优先于自动策略：清除 auto_disabled 标记；手动启用时重置连续失败计时起点。
	_, err := s.db.ExecContext(ctx, `UPDATE source SET enabled = ?, auto_disabled = 0, failed_since = CASE WHEN ? = 1 THEN '' ELSE failed_since END, updated_at = ? WHERE name = ?`, v, v, nowRFC(), name)
	return err
}

// SetSourceAutoState 由后台探活自动停用/自动恢复调用，显式维护 auto_disabled 标记。
func (s *Store) SetSourceAutoState(ctx context.Context, name string, enabled, autoDisabled bool) error {
	s.ensureBR1Schema(ctx)
	en, ad := 0, 0
	if enabled {
		en = 1
	}
	if autoDisabled {
		ad = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE source SET enabled = ?, auto_disabled = ?, failed_since = CASE WHEN ? = 1 THEN '' ELSE failed_since END, updated_at = ? WHERE name = ?`, en, ad, en, nowRFC(), name)
	return err
}

// ListSourceStates 列出所有来源的运行期健康快照。
func (s *Store) ListSourceStates(ctx context.Context) ([]SourceState, error) {
	s.ensureBR1Schema(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT name, enabled, status, fail_count, empty_streak, last_ok_at, last_error, backoff_until FROM source ORDER BY priority DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceState
	for rows.Next() {
		var st SourceState
		var enabled int
		if err := rows.Scan(&st.Name, &enabled, &st.Health, &st.FailCount, &st.EmptyStreak, &st.LastOKAt, &st.LastError, &st.BackoffUntil); err != nil {
			return nil, err
		}
		st.Enabled = enabled != 0
		if !st.Enabled {
			st.Health = "disabled"
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// RecordSourceCall 记录一次来源调用（成功/失败 + 是否 0 条），更新健康与空结果连续计数。
// 规则：失败 1 次起 degraded、达到 failThreshold 次 failed、成功一次恢复 ok 并清零；
// 空结果连续计数不改健康状态；不自动停用、不自动删除。
func (s *Store) RecordSourceCall(ctx context.Context, name string, ok bool, itemCount int, errText string, failThreshold int, emptyHintThreshold int) (SourceState, error) {
	s.ensureBR1Schema(ctx)
	if failThreshold <= 0 {
		failThreshold = 3
	}
	if emptyHintThreshold <= 0 {
		emptyHintThreshold = 3
	}
	now := time.Now().UTC()
	src, err := s.GetSource(ctx, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			src = Source{Name: name, Kind: "site", Enabled: true, Status: "ok"}
		} else {
			return SourceState{}, err
		}
	}
	if ok {
		src.Status = "ok"
		src.FailCount = 0
		src.LastOKAt = now.Format(time.RFC3339)
		src.LastError = ""
		src.BackoffUntil = ""
		src.FailedSince = ""
		if itemCount == 0 {
			src.EmptyStreak++
		} else {
			src.EmptyStreak = 0
		}
	} else {
		src.FailCount++
		if src.FailedSince == "" {
			src.FailedSince = now.Format(time.RFC3339)
		}
		src.LastError = errText
		src.EmptyStreak = 0
		switch {
		case src.FailCount >= failThreshold:
			src.Status = "failed"
		case src.FailCount >= 1:
			src.Status = "degraded"
		default:
			src.Status = "ok"
		}
		backoff := time.Duration(1<<min(src.FailCount-1, 4)) * 30 * time.Second
		if backoff > 15*time.Minute {
			backoff = 15 * time.Minute
		}
		src.BackoffUntil = now.Add(backoff).Format(time.RFC3339)
	}
	enabled := 0
	if src.Enabled {
		enabled = 1
	}
	nowStr := now.Format(time.RFC3339)
	_, err = s.db.ExecContext(ctx, `
INSERT INTO source (name, kind, priority, tags, enabled, status, fail_count, empty_streak, last_ok_at, last_error, backoff_until, failed_since, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  status=excluded.status, fail_count=excluded.fail_count, empty_streak=excluded.empty_streak,
  last_ok_at=excluded.last_ok_at, last_error=excluded.last_error,
  backoff_until=excluded.backoff_until, failed_since=excluded.failed_since, updated_at=excluded.updated_at`,
		src.Name, src.Kind, src.Priority, src.Tags, enabled, src.Status, src.FailCount, src.EmptyStreak,
		src.LastOKAt, src.LastError, src.BackoffUntil, src.FailedSince, nowStr, nowStr)
	if err != nil {
		return SourceState{}, err
	}
	st := SourceState{
		Name: src.Name, Enabled: src.Enabled, Health: src.Status,
		FailCount: src.FailCount, EmptyStreak: src.EmptyStreak,
		LastOKAt: src.LastOKAt, LastError: src.LastError, BackoffUntil: src.BackoffUntil,
	}
	if !st.Enabled {
		st.Health = "disabled"
	}
	return st, nil
}

type rowScanner interface{ Scan(dest ...any) error }

func scanSource(r rowScanner) (Source, error) {
	var s Source
	var enabled int
	var autoDis int
	err := r.Scan(&s.Name, &s.Kind, &s.Priority, &s.Tags, &enabled, &s.Status, &s.FailCount, &s.EmptyStreak, &s.LastOKAt, &s.LastError, &s.BackoffUntil, &autoDis, &s.FailedSince)
	s.Enabled = enabled != 0
	s.AutoDisabled = autoDis != 0
	if s.EmptyStreak >= 3 && err == nil {
		s.Hint = "empty_streak"
	}
	return s, err
}

// SourceStat 是检索历史里单个来源的状态明细（状态 / 条数 / 耗时 / 失败原因）。
type SourceStat struct {
	Source    string `json:"source"`
	Status    string `json:"status"`
	Count     int    `json:"count"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Error     string `json:"error"`
}

type SearchRequest struct {
	ID           int64
	Keyword      string
	KeywordNorm  string
	Type         string
	Year         string
	StartedAt    string
	ElapsedMS    int64
	HitSources   int
	SourceCount  int
	TotalResults int
	InvalidCount int
	Cached       bool
	DetailJSON   string
	Sources      []SourceStat
}

type SearchResult struct {
	ID             int64
	RequestID      int64
	Source         string
	Title          string
	ShareURL       string
	PanType        string
	Quality        string
	ExtractCode    string
	InfoHash       string
	Size           string
	Landing        string
	InLibrary      bool
	InLibraryLevel string
	PublishedAt    string
}

// ensureSearchSchema 为旧库补齐检索历史的新增列（幂等，向后兼容）。
func (s *Store) ensureSearchSchema(ctx context.Context) error {
	additions := []struct{ table, col, ddl string }{
		{"search_request", "type", "ALTER TABLE search_request ADD COLUMN type TEXT NOT NULL DEFAULT ''"},
		{"search_request", "year", "ALTER TABLE search_request ADD COLUMN year TEXT NOT NULL DEFAULT ''"},
		{"search_request", "total_results", "ALTER TABLE search_request ADD COLUMN total_results INTEGER NOT NULL DEFAULT 0"},
		{"search_request", "invalid_count", "ALTER TABLE search_request ADD COLUMN invalid_count INTEGER NOT NULL DEFAULT 0"},
		{"search_request", "cached", "ALTER TABLE search_request ADD COLUMN cached INTEGER NOT NULL DEFAULT 0"},
		{"search_result", "extract_code", "ALTER TABLE search_result ADD COLUMN extract_code TEXT NOT NULL DEFAULT ''"},
		{"search_result", "info_hash", "ALTER TABLE search_result ADD COLUMN info_hash TEXT NOT NULL DEFAULT ''"},
		{"search_result", "size", "ALTER TABLE search_result ADD COLUMN size TEXT NOT NULL DEFAULT ''"},
		{"search_result", "landing", "ALTER TABLE search_result ADD COLUMN landing TEXT NOT NULL DEFAULT ''"},
		{"search_result", "in_library_level", "ALTER TABLE search_result ADD COLUMN in_library_level TEXT NOT NULL DEFAULT ''"},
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

func (s *Store) InsertSearchRequest(ctx context.Context, r SearchRequest, results []SearchResult) (int64, error) {
	if err := s.ensureSearchSchema(ctx); err != nil {
		return 0, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if r.StartedAt == "" {
		r.StartedAt = now
	}
	detail := r.DetailJSON
	if detail == "" && len(r.Sources) > 0 {
		if b, err := json.Marshal(r.Sources); err == nil {
			detail = string(b)
		}
	}
	cached := 0
	if r.Cached {
		cached = 1
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO search_request (keyword, keyword_norm, type, year, started_at, elapsed_ms, hit_sources, source_count, total_results, invalid_count, cached, detail_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Keyword, r.KeywordNorm, r.Type, r.Year, r.StartedAt, r.ElapsedMS, r.HitSources, r.SourceCount,
		r.TotalResults, r.InvalidCount, cached, detail)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	for _, it := range results {
		inLib := 0
		if it.InLibrary {
			inLib = 1
		}
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO search_result (request_id, source, title, share_url, pan_type, quality, extract_code, info_hash, size, landing, in_library, in_library_level, published_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, it.Source, it.Title, it.ShareURL, it.PanType, it.Quality, it.ExtractCode, it.InfoHash,
			it.Size, it.Landing, inLib, it.InLibraryLevel, it.PublishedAt, now); err != nil {
			return id, err
		}
	}
	return id, nil
}

func (s *Store) ListSearchRequests(ctx context.Context, limit int) ([]SearchRequest, error) {
	if err := s.ensureSearchSchema(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, keyword, keyword_norm, type, year, started_at, elapsed_ms, hit_sources, source_count, total_results, invalid_count, cached, detail_json FROM search_request ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchRequest
	for rows.Next() {
		var r SearchRequest
		var cached int
		if err := rows.Scan(&r.ID, &r.Keyword, &r.KeywordNorm, &r.Type, &r.Year, &r.StartedAt,
			&r.ElapsedMS, &r.HitSources, &r.SourceCount, &r.TotalResults, &r.InvalidCount, &cached, &r.DetailJSON); err != nil {
			return nil, err
		}
		r.Cached = cached != 0
		if r.DetailJSON != "" {
			var stats []SourceStat
			if err := json.Unmarshal([]byte(r.DetailJSON), &stats); err == nil {
				r.Sources = stats
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ListSearchResults(ctx context.Context, requestID int64) ([]SearchResult, error) {
	if err := s.ensureSearchSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, request_id, source, title, share_url, pan_type, quality, extract_code, info_hash, size, landing, in_library, in_library_level, published_at FROM search_result WHERE request_id = ? ORDER BY id ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchResult
	for rows.Next() {
		var r SearchResult
		var inLib int
		if err := rows.Scan(&r.ID, &r.RequestID, &r.Source, &r.Title, &r.ShareURL, &r.PanType, &r.Quality,
			&r.ExtractCode, &r.InfoHash, &r.Size, &r.Landing, &inLib, &r.InLibraryLevel, &r.PublishedAt); err != nil {
			return nil, err
		}
		r.InLibrary = inLib != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// CleanupSearchHistoryBefore 删除 started_at 早于 cutoff（RFC3339）的检索请求及其全部结果行，
// 返回删除的请求条数（BR-1 §7.3 历史保留期）。days <= 0 时由调用方负责不调（不清理语义）。
func (s *Store) CleanupSearchHistoryBefore(ctx context.Context, cutoff string) (int64, error) {
	if err := s.ensureSearchSchema(ctx); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM search_result WHERE request_id IN (SELECT id FROM search_request WHERE started_at < ?)`, cutoff); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM search_request WHERE started_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

type UpstreamNotice struct {
	ID          int64
	Repo        string
	SHA         string
	Kind        string
	Plugin      string
	Title       string
	SeenAt      string
	Adopted     bool
	AdoptedName string
	AdoptedKind string
	AdoptedURL  string
	AdoptedAt   string
}

// InsertUpstreamNotice 幂等写入上游来源变更提示（同一 sha+plugin 只留一条）。
func (s *Store) InsertUpstreamNotice(ctx context.Context, n UpstreamNotice) (bool, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO upstream_notice (repo, sha, kind, plugin, title, seen_at)
VALUES (?, ?, ?, ?, ?, ?)`, n.Repo, n.SHA, n.Kind, n.Plugin, n.Title, now)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

const upstreamNoticeCols = `id, repo, sha, kind, plugin, title, seen_at, adopted, adopted_name, adopted_kind, adopted_url, adopted_at`

func scanUpstreamNotice(sc interface{ Scan(...any) error }) (UpstreamNotice, error) {
	var n UpstreamNotice
	var adopted int
	if err := sc.Scan(&n.ID, &n.Repo, &n.SHA, &n.Kind, &n.Plugin, &n.Title, &n.SeenAt,
		&adopted, &n.AdoptedName, &n.AdoptedKind, &n.AdoptedURL, &n.AdoptedAt); err != nil {
		return UpstreamNotice{}, err
	}
	n.Adopted = adopted != 0
	return n, nil
}

func (s *Store) ListUpstreamNotices(ctx context.Context, limit int) ([]UpstreamNotice, error) {
	if limit <= 0 {
		limit = 50
	}
	s.ensureBR1Schema(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT `+upstreamNoticeCols+` FROM upstream_notice ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpstreamNotice
	for rows.Next() {
		n, err := scanUpstreamNotice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetUpstreamNotice 按 id 取一条提示（不存在返回 sql.ErrNoRows）。
func (s *Store) GetUpstreamNotice(ctx context.Context, id int64) (UpstreamNotice, error) {
	s.ensureBR1Schema(ctx)
	row := s.db.QueryRowContext(ctx, `SELECT `+upstreamNoticeCols+` FROM upstream_notice WHERE id = ?`, id)
	return scanUpstreamNotice(row)
}

// MarkUpstreamNoticeAdopted 幂等标记提示已采纳（adopted=0 → 1）。
// 返回 changed=true 表示本次从「未采纳」变为「已采纳」；重复采纳返回 false（幂等）。
func (s *Store) MarkUpstreamNoticeAdopted(ctx context.Context, id int64, name, kind, rawURL string) (bool, error) {
	s.ensureBR1Schema(ctx)
	now := nowRFC()
	res, err := s.db.ExecContext(ctx, `
UPDATE upstream_notice SET adopted = 1, adopted_name = ?, adopted_kind = ?, adopted_url = ?, adopted_at = ?
WHERE id = ? AND adopted = 0`, name, kind, rawURL, now, id)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

// ListAdoptedUpstreamSources 返回已采纳的提示（按采纳先后升序）；检索时合并到来源清单。
func (s *Store) ListAdoptedUpstreamSources(ctx context.Context) ([]UpstreamNotice, error) {
	s.ensureBR1Schema(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT `+upstreamNoticeCols+` FROM upstream_notice WHERE adopted = 1 ORDER BY adopted_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpstreamNotice
	for rows.Next() {
		n, err := scanUpstreamNotice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---------- BR-2 转存与跨盘复制 ----------

type Credential struct {
	ID            int64
	Name          string
	Ciphertext    string
	Nonce         string
	Status        string
	LastCheckedAt string
	UpdatedAt     string
}

func (s *Store) PutCredential(ctx context.Context, name, ciphertext, nonce string) error {
	now := nowRFC()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO credential (name, ciphertext, nonce, status, last_checked_at, updated_at)
VALUES (?, ?, ?, 'ok', ?, ?)
ON CONFLICT(name) DO UPDATE SET ciphertext=excluded.ciphertext, nonce=excluded.nonce, status='ok', updated_at=excluded.updated_at`,
		name, ciphertext, nonce, now, now)
	return err
}

func (s *Store) GetCredential(ctx context.Context, name string) (Credential, error) {
	var c Credential
	err := s.db.QueryRowContext(ctx, `SELECT id, name, ciphertext, nonce, status, last_checked_at, updated_at FROM credential WHERE name = ?`, name).
		Scan(&c.ID, &c.Name, &c.Ciphertext, &c.Nonce, &c.Status, &c.LastCheckedAt, &c.UpdatedAt)
	return c, err
}

func (s *Store) SetCredentialStatus(ctx context.Context, name, status string) error {
	now := nowRFC()
	_, err := s.db.ExecContext(ctx, `UPDATE credential SET status = ?, last_checked_at = ?, updated_at = ? WHERE name = ?`, status, now, now, name)
	return err
}

// ---------- 账号级风控冷却（BR-2 §6） ----------

// GetAccountCooldown 读取账号风控冷却状态（level=0/零值 until 表示无冷却记录）。
func (s *Store) GetAccountCooldown(ctx context.Context, name string) (level int, until time.Time, err error) {
	var untilStr string
	err = s.db.QueryRowContext(ctx, `SELECT level, until_at FROM account_cooldown WHERE name = ?`, name).
		Scan(&level, &untilStr)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, err
	}
	if untilStr != "" {
		until, _ = time.Parse(time.RFC3339Nano, untilStr)
	}
	return level, until, nil
}

// SetAccountCooldown 写入/更新账号风控冷却（持久化，重启不清零）。
func (s *Store) SetAccountCooldown(ctx context.Context, name string, level int, until time.Time) error {
	now := nowRFC()
	u := ""
	if !until.IsZero() {
		u = until.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO account_cooldown (name, level, until_at, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET level=excluded.level, until_at=excluded.until_at, updated_at=excluded.updated_at`,
		name, level, u, now)
	return err
}

// ClearAccountCooldown 清零账号风控升级档位（连续正常之后调用）。
func (s *Store) ClearAccountCooldown(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM account_cooldown WHERE name = ?`, name)
	return err
}

// DeleteCredential 解绑：删除该网盘的凭据记录。
func (s *Store) DeleteCredential(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM credential WHERE name = ?`, name)
	return err
}

func (s *Store) ListCredentials(ctx context.Context) ([]Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, ciphertext, nonce, status, last_checked_at, updated_at FROM credential ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		var c Credential
		if err := rows.Scan(&c.ID, &c.Name, &c.Ciphertext, &c.Nonce, &c.Status, &c.LastCheckedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const (
	TransferPending      = "pending"
	TransferResolving    = "resolving"
	TransferTransferring = "transferring"
	TransferVerifying    = "verifying"
	TransferDone         = "done"
	TransferFailed       = "failed"
	TransferAuthInvalid  = "auth_invalid"
	TransferRateLimited  = "rate_limited"
	// TransferSkipped 表示目标已存在、按 BR-2 §3/§5 直接跳过（transfer 流程收敛时使用）。
	TransferSkipped = "skipped"
)

type TransferTask struct {
	ID            int64
	IdemKey       string
	Kind          string
	State         string
	ShareURL      string
	TargetDir     string
	FailureReason string
	RawError      string
	ElapsedMS     int64
	Attempts      int
	CreatedAt     string
	UpdatedAt     string
}

type TransferSubtask struct {
	ID            int64
	TaskID        int64
	FilePath      string
	Size          int64
	UploadedParts int
	TotalParts    int
	State         string
	Reason        string
}

// CreateTransferTaskIfAbsent 幂等创建任务：同 idem_key 返回已有任务且 created=false。
func (s *Store) CreateTransferTaskIfAbsent(ctx context.Context, t TransferTask) (TransferTask, bool, error) {
	if existing, err := s.GetTransferTaskByIdem(ctx, t.IdemKey); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return TransferTask{}, false, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if t.State == "" {
		t.State = TransferPending
	}
	if t.Kind == "" {
		t.Kind = "share"
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO transfer_task (idem_key, kind, state, share_url, target_dir, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`, t.IdemKey, t.Kind, t.State, t.ShareURL, t.TargetDir, now, now)
	if err != nil {
		return TransferTask{}, false, err
	}
	id, _ := res.LastInsertId()
	t.ID = id
	t.CreatedAt, t.UpdatedAt = now, now
	_, _ = s.db.ExecContext(ctx, `
INSERT INTO transfer_record (idem_key, task_id, result, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(idem_key) DO UPDATE SET task_id=excluded.task_id, updated_at=excluded.updated_at`,
		t.IdemKey, id, t.State, now, now)
	return t, true, nil
}

func (s *Store) GetTransferTaskByIdem(ctx context.Context, idemKey string) (TransferTask, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, idem_key, kind, state, share_url, target_dir, failure_reason, raw_error, elapsed_ms, attempts, created_at, updated_at FROM transfer_task WHERE idem_key = ?`, idemKey)
	return scanTransferTask(row)
}

func (s *Store) GetTransferTask(ctx context.Context, id int64) (TransferTask, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, idem_key, kind, state, share_url, target_dir, failure_reason, raw_error, elapsed_ms, attempts, created_at, updated_at FROM transfer_task WHERE id = ?`, id)
	return scanTransferTask(row)
}

func scanTransferTask(r rowScanner) (TransferTask, error) {
	var t TransferTask
	err := r.Scan(&t.ID, &t.IdemKey, &t.Kind, &t.State, &t.ShareURL, &t.TargetDir, &t.FailureReason, &t.RawError, &t.ElapsedMS, &t.Attempts, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

func (s *Store) UpdateTransferTask(ctx context.Context, t TransferTask) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE transfer_task SET state=?, failure_reason=?, raw_error=?, elapsed_ms=?, attempts=?, updated_at=? WHERE id=?`,
		t.State, t.FailureReason, t.RawError, t.ElapsedMS, t.Attempts, nowRFC(), t.ID)
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE transfer_record SET result=?, updated_at=? WHERE idem_key=?`, t.State, nowRFC(), t.IdemKey)
	return nil
}

func (s *Store) ListTransferTasksByState(ctx context.Context, states ...string) ([]TransferTask, error) {
	if len(states) == 0 {
		return nil, nil
	}
	q := `SELECT id, idem_key, kind, state, share_url, target_dir, failure_reason, raw_error, elapsed_ms, attempts, created_at, updated_at FROM transfer_task WHERE state IN (`
	args := make([]any, 0, len(states))
	for i, st := range states {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, st)
	}
	q += ") ORDER BY id ASC"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TransferTask
	for rows.Next() {
		t, err := scanTransferTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) ListTransferTasks(ctx context.Context, limit int) ([]TransferTask, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, idem_key, kind, state, share_url, target_dir, failure_reason, raw_error, elapsed_ms, attempts, created_at, updated_at FROM transfer_task ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TransferTask
	for rows.Next() {
		t, err := scanTransferTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpsertTransferSubtask(ctx context.Context, st TransferSubtask) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	if st.ID > 0 {
		_, err := s.db.ExecContext(ctx, `UPDATE transfer_subtask SET file_path=?, size=?, uploaded_parts=?, total_parts=?, state=?, reason=?, updated_at=? WHERE id=?`,
			st.FilePath, st.Size, st.UploadedParts, st.TotalParts, st.State, st.Reason, now, st.ID)
		return st.ID, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO transfer_subtask (task_id, file_path, size, uploaded_parts, total_parts, state, reason, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.TaskID, st.FilePath, st.Size, st.UploadedParts, st.TotalParts, st.State, st.Reason, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ListTransferSubtasks(ctx context.Context, taskID int64) ([]TransferSubtask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, file_path, size, uploaded_parts, total_parts, state, reason FROM transfer_subtask WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TransferSubtask
	for rows.Next() {
		var st TransferSubtask
		if err := rows.Scan(&st.ID, &st.TaskID, &st.FilePath, &st.Size, &st.UploadedParts, &st.TotalParts, &st.State, &st.Reason); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) CountTransferTasks(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM transfer_task`).Scan(&n)
	return n, err
}

// ---------- BR-7 健康与告警 ----------

const (
	ProbeOK       = "ok"
	ProbeFail     = "fail"
	ProbeNoSignal = "no_signal"
)

type ProbeRecord struct {
	ID        int64
	RoundID   string
	Target    string
	Kind      string
	Result    string
	ElapsedMS int64
	Detail    string
	Raw       string
	CreatedAt string
}

func (s *Store) InsertProbeRecord(ctx context.Context, p ProbeRecord) error {
	if p.RoundID == "" {
		p.RoundID = time.Now().UTC().Format("20060102T150405")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO probe_record (round_id, target, kind, result, elapsed_ms, detail, raw, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.RoundID, p.Target, p.Kind, p.Result, p.ElapsedMS, p.Detail, p.Raw, nowRFC())
	return err
}

func (s *Store) LatestProbeRecords(ctx context.Context, limit int) ([]ProbeRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, round_id, target, kind, result, elapsed_ms, detail, raw, created_at FROM probe_record ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProbeRecord
	for rows.Next() {
		var p ProbeRecord
		if err := rows.Scan(&p.ID, &p.RoundID, &p.Target, &p.Kind, &p.Result, &p.ElapsedMS, &p.Detail, &p.Raw, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FirstFailureSince 返回某目标在 since 之后的最早一次失败时间（BR-7.11）。
// 仅统计 failed/timeout；no_signal（BR-7.12）既不算成功也不算失败。
func (s *Store) FirstFailureSince(ctx context.Context, target string, since time.Time) (time.Time, error) {
	var ts string
	err := s.db.QueryRowContext(ctx, `SELECT created_at FROM probe_record WHERE target = ? AND result IN ('failed','timeout') AND created_at >= ? ORDER BY id ASC LIMIT 1`, target, since.UTC().Format(time.RFC3339Nano)).Scan(&ts)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, ts)
}

type AlertState struct {
	ID             int64
	DedupeKey      string
	Level          string
	State          string
	Title          string
	Detail         string
	FirstSeenAt    string
	ResolvedAt     string
	LastNotifiedAt string
	UpdatedAt      string
}

func (s *Store) GetAlertState(ctx context.Context, dedupeKey string) (AlertState, error) {
	var a AlertState
	err := s.db.QueryRowContext(ctx, `SELECT id, dedupe_key, level, state, title, detail, first_seen_at, resolved_at, last_notified_at, updated_at FROM alert_state WHERE dedupe_key = ?`, dedupeKey).
		Scan(&a.ID, &a.DedupeKey, &a.Level, &a.State, &a.Title, &a.Detail, &a.FirstSeenAt, &a.ResolvedAt, &a.LastNotifiedAt, &a.UpdatedAt)
	return a, err
}

func (s *Store) UpsertAlertState(ctx context.Context, a AlertState) error {
	now := nowRFC()
	if a.FirstSeenAt == "" {
		a.FirstSeenAt = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO alert_state (dedupe_key, level, state, title, detail, first_seen_at, resolved_at, last_notified_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(dedupe_key) DO UPDATE SET
  level=excluded.level, state=excluded.state, title=excluded.title, detail=excluded.detail,
  resolved_at=CASE WHEN excluded.resolved_at <> '' THEN excluded.resolved_at ELSE alert_state.resolved_at END,
  last_notified_at=excluded.last_notified_at, updated_at=excluded.updated_at`,
		a.DedupeKey, a.Level, a.State, a.Title, a.Detail, a.FirstSeenAt, a.ResolvedAt, a.LastNotifiedAt, now)
	return err
}

func (s *Store) ListAlertStates(ctx context.Context, state string) ([]AlertState, error) {
	q := `SELECT id, dedupe_key, level, state, title, detail, first_seen_at, resolved_at, last_notified_at, updated_at FROM alert_state`
	args := []any{}
	if state != "" {
		q += ` WHERE state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertState
	for rows.Next() {
		var a AlertState
		if err := rows.Scan(&a.ID, &a.DedupeKey, &a.Level, &a.State, &a.Title, &a.Detail, &a.FirstSeenAt, &a.ResolvedAt, &a.LastNotifiedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type Notifier struct {
	ID       int64
	Name     string
	Kind     string
	Endpoint string
	Secret   string
	Enabled  bool
}

func (s *Store) UpsertNotifier(ctx context.Context, n Notifier) error {
	enabled := 0
	if n.Enabled {
		enabled = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO notifier (name, kind, endpoint, secret, enabled, updated_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET kind=excluded.kind, endpoint=excluded.endpoint, secret=excluded.secret, enabled=excluded.enabled, updated_at=excluded.updated_at`,
		n.Name, n.Kind, n.Endpoint, n.Secret, enabled, nowRFC())
	return err
}

func (s *Store) ListNotifiers(ctx context.Context) ([]Notifier, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, kind, endpoint, secret, enabled FROM notifier ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notifier
	for rows.Next() {
		var n Notifier
		var enabled int
		if err := rows.Scan(&n.ID, &n.Name, &n.Kind, &n.Endpoint, &n.Secret, &enabled); err != nil {
			return nil, err
		}
		n.Enabled = enabled != 0
		out = append(out, n)
	}
	return out, rows.Err()
}

type NotifyLog struct {
	ID        int64
	Notifier  string
	DedupeKey string
	Level     string
	Title     string
	Attempts  int
	OK        bool
	Error     string
}

func (s *Store) InsertNotifyLog(ctx context.Context, l NotifyLog) error {
	ok := 0
	if l.OK {
		ok = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO notify_log (notifier, dedupe_key, level, title, attempts, ok, error, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		l.Notifier, l.DedupeKey, l.Level, l.Title, l.Attempts, ok, l.Error, nowRFC())
	return err
}

func (s *Store) ListNotifyLogs(ctx context.Context, limit int) ([]NotifyLog, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, notifier, dedupe_key, level, title, attempts, ok, error FROM notify_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NotifyLog
	for rows.Next() {
		var l NotifyLog
		var ok int
		if err := rows.Scan(&l.ID, &l.Notifier, &l.DedupeKey, &l.Level, &l.Title, &l.Attempts, &ok, &l.Error); err != nil {
			return nil, err
		}
		l.OK = ok != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

// HasNotifySuccess 判断某 dedupe_key 是否已成功推送过（去重）。
func (s *Store) HasNotifySuccess(ctx context.Context, dedupeKey string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notify_log WHERE dedupe_key = ? AND ok = 1`, dedupeKey).Scan(&n)
	return n > 0, err
}

// ---------- BR-8 不变量守护 ----------

type InvariantCheck struct {
	ID        int64
	Invariant string
	API       string
	FieldPath string
	Value     string
	Verdict   string // ok | violated | no_signal
	ReadAt    string
	Detail    string
}

func (s *Store) InsertInvariantCheck(ctx context.Context, c InvariantCheck) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO invariant_check (invariant, api, field_path, value, verdict, read_at, detail) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.Invariant, c.API, c.FieldPath, c.Value, c.Verdict, c.ReadAt, c.Detail)
	return err
}

func (s *Store) LatestInvariantChecks(ctx context.Context, invariant string) ([]InvariantCheck, error) {
	q := `SELECT id, invariant, api, field_path, value, verdict, read_at, detail FROM invariant_check`
	args := []any{}
	if invariant != "" {
		q += ` WHERE invariant = ?`
		args = append(args, invariant)
	}
	q += ` ORDER BY id DESC LIMIT 200`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InvariantCheck
	for rows.Next() {
		var c InvariantCheck
		if err := rows.Scan(&c.ID, &c.Invariant, &c.API, &c.FieldPath, &c.Value, &c.Verdict, &c.ReadAt, &c.Detail); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetInvariantState(ctx context.Context, invariant string) (state string, firstSeenAt string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT state, first_seen_at FROM invariant_state WHERE invariant = ?`, invariant).Scan(&state, &firstSeenAt)
	return
}

func (s *Store) UpsertInvariantState(ctx context.Context, invariant, state, firstSeenAt string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO invariant_state (invariant, state, first_seen_at, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT(invariant) DO UPDATE SET state=excluded.state, first_seen_at=excluded.first_seen_at, updated_at=excluded.updated_at`,
		invariant, state, firstSeenAt, nowRFC())
	return err
}

type EmbySyncAudit struct {
	ID         int64
	Operator   string
	SwitchName string
	OldValue   string
	NewValue   string
	Reason     string
	CreatedAt  string
}

func (s *Store) InsertEmbySyncAudit(ctx context.Context, a EmbySyncAudit) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO emby_sync_audit (operator, switch_name, old_value, new_value, reason, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		a.Operator, a.SwitchName, a.OldValue, a.NewValue, a.Reason, nowRFC())
	return err
}

func (s *Store) ListEmbySyncAudits(ctx context.Context, limit int) ([]EmbySyncAudit, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, operator, switch_name, old_value, new_value, reason, created_at FROM emby_sync_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmbySyncAudit
	for rows.Next() {
		var a EmbySyncAudit
		if err := rows.Scan(&a.ID, &a.Operator, &a.SwitchName, &a.OldValue, &a.NewValue, &a.Reason, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- BR-9 容量与配额 ----------

type CapacitySnapshot struct {
	ID         int64
	Target     string
	Total      int64
	Used       int64
	Free       int64
	Source     string
	Signal     string
	Detail     string
	CapturedAt string
}

func (s *Store) InsertCapacitySnapshot(ctx context.Context, c CapacitySnapshot) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO capacity_snapshot (target, total, used, free, source, signal, detail, captured_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Target, c.Total, c.Used, c.Free, c.Source, c.Signal, c.Detail, nowRFC())
	return err
}

// LatestCapacity 返回每个 target 的最新一条快照。
func (s *Store) LatestCapacity(ctx context.Context) ([]CapacitySnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, target, total, used, free, source, signal, detail, captured_at
FROM capacity_snapshot c
WHERE id = (SELECT MAX(id) FROM capacity_snapshot WHERE target = c.target)
ORDER BY target`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CapacitySnapshot
	for rows.Next() {
		var c CapacitySnapshot
		if err := rows.Scan(&c.ID, &c.Target, &c.Total, &c.Used, &c.Free, &c.Source, &c.Signal, &c.Detail, &c.CapturedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- BR-10 统一入口与认证 ----------

type ExposureItem struct {
	ID            int64
	Service       string
	Addr          string
	PublicVisible bool
	AuthState     string
	RiskLevel     string
}

func (s *Store) UpsertExposureItem(ctx context.Context, e ExposureItem) error {
	vis := 0
	if e.PublicVisible {
		vis = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO exposure_item (service, addr, public_visible, auth_state, risk_level, updated_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(service) DO UPDATE SET addr=excluded.addr, public_visible=excluded.public_visible, auth_state=excluded.auth_state, risk_level=excluded.risk_level, updated_at=excluded.updated_at`,
		e.Service, e.Addr, vis, e.AuthState, e.RiskLevel, nowRFC())
	return err
}

func (s *Store) ListExposureItems(ctx context.Context) ([]ExposureItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, service, addr, public_visible, auth_state, risk_level FROM exposure_item ORDER BY service`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExposureItem
	for rows.Next() {
		var e ExposureItem
		var vis int
		if err := rows.Scan(&e.ID, &e.Service, &e.Addr, &vis, &e.AuthState, &e.RiskLevel); err != nil {
			return nil, err
		}
		e.PublicVisible = vis != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

type LoginLog struct {
	ID        int64
	Username  string
	IP        string
	UA        string
	OK        bool
	Locked    bool // true 表示因处于锁定期被拒绝，未真实校验密码
	CreatedAt string
}

func (s *Store) InsertLoginLog(ctx context.Context, l LoginLog) error {
	ok := 0
	if l.OK {
		ok = 1
	}
	locked := 0
	if l.Locked && !l.OK {
		locked = 1
	}
	createdAt := l.CreatedAt
	if createdAt == "" {
		createdAt = nowRFC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO login_log (username, ip, ua, ok, locked, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		l.Username, l.IP, l.UA, ok, locked, createdAt)
	return err
}

// CountRecentLoginFailures 统计某 IP 或账号在窗口内真实密码错误的次数（限速依据，不含锁定期拒绝记录）。
func (s *Store) CountRecentLoginFailures(ctx context.Context, username, ip string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM login_log WHERE ok = 0 AND locked = 0 AND created_at >= ? AND (username = ? OR ip = ?)`,
		since.UTC().Format(time.RFC3339Nano), username, ip).Scan(&n)
	return n, err
}

// LatestLoginFailureAt 返回某 IP 或账号最近一次真实密码错误时间（指数退避锁定起点，不含锁定期拒绝记录）。
func (s *Store) LatestLoginFailureAt(ctx context.Context, username, ip string) (time.Time, bool, error) {
	var ts string
	// 按自增 id 取最近一条，避免 RFC3339 有无小数秒混用时的字典序歧义。
	err := s.db.QueryRowContext(ctx, `
SELECT created_at FROM login_log WHERE ok = 0 AND locked = 0 AND (username = ? OR ip = ?) ORDER BY id DESC LIMIT 1`,
		username, ip).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		// 兼容非纳秒格式。
		t2, err2 := time.Parse(time.RFC3339, ts)
		if err2 != nil {
			return time.Time{}, false, err
		}
		t = t2
	}
	return t, true, nil
}

func (s *Store) ListLoginLogs(ctx context.Context, limit int) ([]LoginLog, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, username, ip, ua, ok, locked, created_at FROM login_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoginLog
	for rows.Next() {
		var l LoginLog
		var ok, locked int
		if err := rows.Scan(&l.ID, &l.Username, &l.IP, &l.UA, &ok, &locked, &l.CreatedAt); err != nil {
			return nil, err
		}
		l.OK = ok != 0
		l.Locked = locked != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

type Session struct {
	Token     string
	Username  string
	ExpiresAt string
	CreatedAt string
}

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	now := nowRFC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO session (token, username, expires_at, created_at) VALUES (?, ?, ?, ?)`,
		sess.Token, sess.Username, sess.ExpiresAt, now)
	return err
}

func (s *Store) GetSession(ctx context.Context, token string) (Session, error) {
	var sess Session
	err := s.db.QueryRowContext(ctx, `SELECT token, username, expires_at, created_at FROM session WHERE token = ?`, token).
		Scan(&sess.Token, &sess.Username, &sess.ExpiresAt, &sess.CreatedAt)
	return sess, err
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE token = ?`, token)
	return err
}

type Account struct {
	ID         int64
	Username   string
	PWHash     string
	PWSalt     string
	MustChange bool
}

func (s *Store) UpsertAccount(ctx context.Context, a Account) error {
	mc := 0
	if a.MustChange {
		mc = 1
	}
	now := nowRFC()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO account (username, pw_hash, pw_salt, must_change, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(username) DO UPDATE SET pw_hash=excluded.pw_hash, pw_salt=excluded.pw_salt, must_change=excluded.must_change, updated_at=excluded.updated_at`,
		a.Username, a.PWHash, a.PWSalt, mc, now, now)
	return err
}

func (s *Store) GetAccount(ctx context.Context, username string) (Account, error) {
	var a Account
	var mc int
	err := s.db.QueryRowContext(ctx, `SELECT id, username, pw_hash, pw_salt, must_change FROM account WHERE username = ?`, username).
		Scan(&a.ID, &a.Username, &a.PWHash, &a.PWSalt, &mc)
	a.MustChange = mc != 0
	return a, err
}

func (s *Store) CountAccounts(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account`).Scan(&n)
	return n, err
}

// ---------- BR-11 报告、留存与配置快照 ----------

type Report struct {
	ID          string
	StartedAt   string
	ElapsedMS   int64
	OK          bool
	SummaryJSON string
	CreatedAt   string
}

func (s *Store) InsertReport(ctx context.Context, r Report) error {
	ok := 0
	if r.OK {
		ok = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO report (id, started_at, elapsed_ms, ok, summary_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, r.StartedAt, r.ElapsedMS, ok, r.SummaryJSON, nowRFC())
	return err
}

func (s *Store) ListReports(ctx context.Context, limit int) ([]Report, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, started_at, elapsed_ms, ok, summary_json, created_at FROM report ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		var ok int
		if err := rows.Scan(&r.ID, &r.StartedAt, &r.ElapsedMS, &ok, &r.SummaryJSON, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.OK = ok != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) InsertReportArtifact(ctx context.Context, reportID, day, kind, path string, size int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO report_artifact (report_id, day, kind, path, bytes, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		reportID, day, kind, path, size, nowRFC())
	return err
}

func (s *Store) ListReportArtifacts(ctx context.Context, day, kind string, limit int) ([]struct {
	ReportID string
	Day      string
	Kind     string
	Path     string
	Bytes    int64
}, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT report_id, day, kind, path, bytes FROM report_artifact`
	args := []any{}
	where := []string{}
	if day != "" {
		where = append(where, "day = ?")
		args = append(args, day)
	}
	if kind != "" {
		where = append(where, "kind = ?")
		args = append(args, kind)
	}
	if len(where) > 0 {
		q += " WHERE " + stringsJoin(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []struct {
		ReportID string
		Day      string
		Kind     string
		Path     string
		Bytes    int64
	}
	for rows.Next() {
		var a struct {
			ReportID string
			Day      string
			Kind     string
			Path     string
			Bytes    int64
		}
		if err := rows.Scan(&a.ReportID, &a.Day, &a.Kind, &a.Path, &a.Bytes); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) DeleteReportArtifactsBefore(ctx context.Context, day string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_artifact WHERE day < ?`, day)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type ConfigSnapshot struct {
	ID          int64
	SHA         string
	ContentJSON string
	CreatedAt   string
}

func (s *Store) InsertConfigSnapshot(ctx context.Context, sha, contentJSON string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO config_snapshot (sha, content_json, created_at) VALUES (?, ?, ?)`, sha, contentJSON, nowRFC())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) LatestConfigSnapshots(ctx context.Context, limit int) ([]ConfigSnapshot, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, sha, content_json, created_at FROM config_snapshot ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConfigSnapshot
	for rows.Next() {
		var c ConfigSnapshot
		if err := rows.Scan(&c.ID, &c.SHA, &c.ContentJSON, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetConfigSnapshot(ctx context.Context, id int64) (ConfigSnapshot, error) {
	var c ConfigSnapshot
	err := s.db.QueryRowContext(ctx, `SELECT id, sha, content_json, created_at FROM config_snapshot WHERE id = ?`, id).
		Scan(&c.ID, &c.SHA, &c.ContentJSON, &c.CreatedAt)
	return c, err
}

// stringsJoin 避免为一个小工具引入 strings 到本文件的依赖歧义。
func stringsJoin(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

// ---------- app_setting（运行时键值设置，115 目录纳管等） ----------

// GetSetting 读取一条键值设置；不存在返回 sql.ErrNoRows。
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_setting WHERE key = ?`, key).Scan(&v)
	return v, err
}

// SetSetting 写入（upsert）一条键值设置。
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_setting (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, nowRFC())
	return err
}
