package store

import (
	"context"
	"database/sql"
	"fmt"
)

// BR-12 迁移记录与校验明细表。
//
// 与 ext_br7_state.go 一致：表按需惰性建（幂等 IF NOT EXISTS），
// 不依赖 schema.sql 迁移，旧库与新库首次使用时都能直接落库。

const migrationRunDDL = `CREATE TABLE IF NOT EXISTS migration_run (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at  TEXT    NOT NULL DEFAULT '',
    ended_at    TEXT    NOT NULL DEFAULT '',
    phase       TEXT    NOT NULL DEFAULT '',
    result      TEXT    NOT NULL DEFAULT '',
    snapshot_id INTEGER NOT NULL DEFAULT 0,
    detail_json TEXT    NOT NULL DEFAULT '',
    created_at  TEXT    NOT NULL DEFAULT ''
);`

const migrationCheckDDL = `CREATE TABLE IF NOT EXISTS migration_check (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id     INTEGER NOT NULL DEFAULT 0,
    kind       TEXT    NOT NULL DEFAULT '',
    name       TEXT    NOT NULL DEFAULT '',
    expected   TEXT    NOT NULL DEFAULT '',
    actual     TEXT    NOT NULL DEFAULT '',
    status     TEXT    NOT NULL DEFAULT '',
    detail     TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL DEFAULT ''
);`

const migrationCheckIndexDDL = `CREATE INDEX IF NOT EXISTS idx_migration_check_run ON migration_check(run_id);`

// MigrationRun 是一次迁移（或演练/回滚）运行的记录。
type MigrationRun struct {
	ID         int64  `json:"id"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
	Phase      string `json:"phase"`
	Result     string `json:"result"`
	SnapshotID int64  `json:"snapshot_id"`
	DetailJSON string `json:"detail_json"`
	CreatedAt  string `json:"created_at"`
}

// MigrationCheck 是某次迁移运行下的一条校验明细。
type MigrationCheck struct {
	ID        int64  `json:"id"`
	RunID     int64  `json:"run_id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Expected  string `json:"expected"`
	Actual    string `json:"actual"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	CreatedAt string `json:"created_at"`
}

// ensureMigrationTables 幂等建表（旧库首次使用时也能直接落库）。
func (s *Store) ensureMigrationTables(ctx context.Context) error {
	for _, ddl := range []string{migrationRunDDL, migrationCheckDDL, migrationCheckIndexDDL} {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

// CreateMigrationRun 新建一次迁移运行记录，返回自增 id。started_at/created_at 统一 UTC RFC3339Nano。
func (s *Store) CreateMigrationRun(ctx context.Context, phase string, snapshotID int64, detailJSON string) (int64, error) {
	if err := s.ensureMigrationTables(ctx); err != nil {
		return 0, err
	}
	now := nowRFC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO migration_run (started_at, ended_at, phase, result, snapshot_id, detail_json, created_at)
		 VALUES (?, '', ?, '', ?, ?, ?)`,
		now, phase, snapshotID, detailJSON, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishMigrationRun 结束一次迁移运行，写入结束时间、结果与明细。
func (s *Store) FinishMigrationRun(ctx context.Context, id int64, result, detailJSON string) error {
	if err := s.ensureMigrationTables(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE migration_run SET ended_at = ?, result = ?, detail_json = ? WHERE id = ?`,
		nowRFC(), result, detailJSON, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("store: migration_run %d 不存在: %w", id, sql.ErrNoRows)
	}
	return nil
}

// AddMigrationCheck 为某次迁移运行追加一条校验明细。
func (s *Store) AddMigrationCheck(ctx context.Context, runID int64, kind, name, expected, actual, status, detail string) error {
	if err := s.ensureMigrationTables(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO migration_check (run_id, kind, name, expected, actual, status, detail, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, kind, name, expected, actual, status, detail, nowRFC())
	return err
}

// ListMigrationRuns 按 id 倒序列出最近的迁移运行记录。
func (s *Store) ListMigrationRuns(ctx context.Context, limit int) ([]MigrationRun, error) {
	if err := s.ensureMigrationTables(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, started_at, ended_at, phase, result, snapshot_id, detail_json, created_at
		 FROM migration_run ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MigrationRun
	for rows.Next() {
		var r MigrationRun
		if err := rows.Scan(&r.ID, &r.StartedAt, &r.EndedAt, &r.Phase, &r.Result,
			&r.SnapshotID, &r.DetailJSON, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListMigrationChecks 列出某次迁移运行的校验明细（按 id 正序）。
func (s *Store) ListMigrationChecks(ctx context.Context, runID int64) ([]MigrationCheck, error) {
	if err := s.ensureMigrationTables(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, run_id, kind, name, expected, actual, status, detail, created_at
		 FROM migration_check WHERE run_id = ? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MigrationCheck
	for rows.Next() {
		var c MigrationCheck
		if err := rows.Scan(&c.ID, &c.RunID, &c.Kind, &c.Name, &c.Expected,
			&c.Actual, &c.Status, &c.Detail, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
