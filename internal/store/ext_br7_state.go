package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// BR-7.5 静默故障状态持久化（与 BR-07 技术方案 §4「已落地」对应）。
//
// 进程内存态的两类状态落 SQLite 表 br7_state，重启后延续且不重计：
//   - kind = crosspan_fails：跨盘复制连续失败计数（单行，key = ''，value = 十进制计数）。
//   - kind = inbox_first_seen：待整理条目首次被扫描看到的时间（key = 条目路径，value = RFC3339Nano UTC）。
//
// 清理策略：
//   - 跨盘复制成功一次 → ResetCrossPanFailures 删除计数行（清零）；
//   - 待整理条目消失 / 整理完成（gone）→ DeleteInboxFirstSeen 删除该路径行。
//
// 本文件为 BR-7.5 专用扩展，不改动 ext.go 已有函数签名；表按需惰性建（幂等 IF NOT EXISTS），
// 因此旧库（已 Migrate 过的线上库）无需再次迁移即可使用。

const (
	br7KindCrossPanFails  = "crosspan_fails"
	br7KindInboxFirstSeen = "inbox_first_seen"
)

const br7StateDDL = `CREATE TABLE IF NOT EXISTS br7_state (
    kind       TEXT NOT NULL,
    key        TEXT NOT NULL DEFAULT '',
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (kind, key)
);`

// ensureBR7StateTable 幂等建表（旧库首次使用时也能直接落库）。
func (s *Store) ensureBR7StateTable(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, br7StateDDL)
	return err
}

// LoadCrossPanFailures 读取持久化的跨盘复制连续失败计数；无记录返回 0。
func (s *Store) LoadCrossPanFailures(ctx context.Context) (int, error) {
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return 0, err
	}
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM br7_state WHERE kind = ? AND key = ''`, br7KindCrossPanFails).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, perr := strconv.Atoi(raw)
	if perr != nil {
		// 脏值按 0 处理，避免计数永久卡死。
		return 0, nil
	}
	if n < 0 {
		n = 0
	}
	return n, nil
}

// SaveCrossPanFailures 写入（upsert）跨盘复制连续失败计数。
func (s *Store) SaveCrossPanFailures(ctx context.Context, n int) error {
	if n < 0 {
		n = 0
	}
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO br7_state (kind, key, value, updated_at) VALUES (?, '', ?, ?)
		ON CONFLICT(kind, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		br7KindCrossPanFails, strconv.Itoa(n), nowRFC())
	return err
}

// ResetCrossPanFailures 清除（清零）持久化的跨盘复制连续失败计数。
func (s *Store) ResetCrossPanFailures(ctx context.Context) error {
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM br7_state WHERE kind = ? AND key = ''`, br7KindCrossPanFails)
	return err
}

// ListInboxFirstSeen 读取全部待整理条目的首次被扫描看到的时间。
func (s *Store) ListInboxFirstSeen(ctx context.Context) (map[string]time.Time, error) {
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT key, value FROM br7_state WHERE kind = ? ORDER BY key`, br7KindInboxFirstSeen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		t, perr := time.Parse(time.RFC3339Nano, v)
		if perr != nil {
			continue // 脏值跳过，不让单行坏数据阻断启动加载
		}
		out[k] = t.UTC()
	}
	return out, rows.Err()
}

// SetInboxFirstSeen 记录单个待整理条目的首次出现时间（upsert；时间统一存 UTC RFC3339Nano）。
func (s *Store) SetInboxFirstSeen(ctx context.Context, path string, first time.Time) error {
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO br7_state (kind, key, value, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(kind, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		br7KindInboxFirstSeen, path, first.UTC().Format(time.RFC3339Nano), nowRFC())
	return err
}

// DeleteInboxFirstSeen 删除单个条目的首次出现时间（条目消失 / 整理完成时清理）。
func (s *Store) DeleteInboxFirstSeen(ctx context.Context, path string) error {
	if err := s.ensureBR7StateTable(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM br7_state WHERE kind = ? AND key = ?`, br7KindInboxFirstSeen, path)
	return err
}
