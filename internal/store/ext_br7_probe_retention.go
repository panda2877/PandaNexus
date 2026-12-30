package store

import (
	"context"
	"strings"
	"time"
)

// BR-7 V-5b：probe_record 保留期清理（与 BR-07 技术方案 §实测数据 V-5b 对应）。
//
// 背景：周期巡检每天约写 7.5k 条 probe_record（~2.7M 行/年），此前无任何 prune/retention。
// 口径：
//   - 删除 created_at 早于 cutoff 的探测记录，返回删除行数；
//   - 保留天数由 health.record_retention_days 控制（默认 30 天；<= 0 表示不清理，由调用方判断）；
//   - 表按需惰性建（幂等 IF NOT EXISTS），旧库无需再次迁移即可使用。

const probeRecordDDL = `CREATE TABLE IF NOT EXISTS probe_record (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    round_id   TEXT    NOT NULL DEFAULT '',
    target     TEXT    NOT NULL,
    kind       TEXT    NOT NULL DEFAULT 'liveness',
    result     TEXT    NOT NULL,
    elapsed_ms INTEGER NOT NULL DEFAULT 0,
    detail     TEXT    NOT NULL DEFAULT '',
    raw        TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL
);`

const probeRecordIndexDDL = `CREATE INDEX IF NOT EXISTS idx_probe_record_target_time ON probe_record(target, created_at);`

// ensureProbeRecordTable 幂等建表（旧库首次使用时也能直接删除）。
func (s *Store) ensureProbeRecordTable(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, probeRecordDDL); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, probeRecordIndexDDL)
	return err
}

// DeleteProbeRecordsBefore 删除 created_at 早于 cutoff 的 probe_record，返回删除的行数。
// cutoff 统一按 UTC RFC3339Nano 比较（与写入格式一致）。
// 保留期 <= 0 的「不清理」语义由调用方负责不调用本方法。
func (s *Store) DeleteProbeRecordsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := s.ensureProbeRecordTable(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM probe_record WHERE created_at < ?`, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// InsertProbeRecordAt 按指定 created_at 写入一条 probe_record（UTC RFC3339Nano）。
// 仅用于保留期清理的离线断言（verify）与单测；运行期写入走 InsertProbeRecord。
func (s *Store) InsertProbeRecordAt(ctx context.Context, p ProbeRecord, createdAt time.Time) error {
	if err := s.ensureProbeRecordTable(ctx); err != nil {
		return err
	}
	if p.RoundID == "" {
		p.RoundID = createdAt.UTC().Format("20060102T150405")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO probe_record (round_id, target, kind, result, elapsed_ms, detail, raw, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.RoundID, p.Target, p.Kind, p.Result, p.ElapsedMS, p.Detail, p.Raw, createdAt.UTC().Format(time.RFC3339Nano))
	return err
}

// CountProbeRecordsByDay 统计 [fromDay,toDay]（YYYYMMDD）内每天写入的 probe_record 条数，
// 返回 key 为 YYYYMMDD 的计数表。供 BR-11.3 导出健康摘要时核对与 probe_record 的一致性。
func (s *Store) CountProbeRecordsByDay(ctx context.Context, fromDay, toDay string) (map[string]int, error) {
	if err := s.ensureProbeRecordTable(ctx); err != nil {
		return nil, err
	}
	conv := func(d string) string {
		if len(d) == 8 {
			return d[:4] + "-" + d[4:6] + "-" + d[6:]
		}
		return d
	}
	from, to := conv(fromDay), conv(toDay)
	rows, err := s.db.QueryContext(ctx,
		`SELECT substr(created_at, 1, 10) AS d, COUNT(*) FROM probe_record WHERE substr(created_at, 1, 10) >= ? AND substr(created_at, 1, 10) <= ? GROUP BY d`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			return nil, err
		}
		out[strings.ReplaceAll(d, "-", "")] = n
	}
	return out, rows.Err()
}
