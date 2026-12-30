package store

import (
	"context"
)

// BR-11 报告留存清理与保留策略落库（docs/tech/br-11-reporting-snapshot.md §2 / §5）。
//
// 口径：
//   - report_artifact.day 为 UTC 日期字符串 "20060102"，按字符串比较即可；
//   - report.started_at 为 RFC3339（可能带偏移），取前 10 位日期 "2006-01-02" 比较；
//   - retention_policy 记录当前生效的保留策略快照（name 主键），由 report.Service.EnforceRetention
//     每次清理后 upsert（配置是权威来源，本表只记录效力，不反读覆盖配置）。
//   - 删除走单条 DELETE（与库内其他写操作一致，不额外包事务）；WAL 下自动提交与
//     其余写路径一致，单写者模型（db.SetMaxOpenConns(1)）保证不与并发写交叉。

// RetentionPolicy 是 retention_policy 表的一行（BR-11 §5 存储对象）。
type RetentionPolicy struct {
	Name        string
	RawDays     int
	SummaryDays int
	MaxBytes    int64
	UpdatedAt   string
}

// UpsertRetentionPolicy 写入/更新一条保留策略（按 name upsert）。
// Name 为空时落 "default"。
func (s *Store) UpsertRetentionPolicy(ctx context.Context, p RetentionPolicy) error {
	if p.Name == "" {
		p.Name = "default"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO retention_policy (name, raw_days, summary_days, max_bytes, updated_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET raw_days = excluded.raw_days, summary_days = excluded.summary_days,
		     max_bytes = excluded.max_bytes, updated_at = excluded.updated_at`,
		p.Name, p.RawDays, p.SummaryDays, p.MaxBytes, nowRFC())
	return err
}

// GetRetentionPolicy 读取一条保留策略；不存在返回 sql.ErrNoRows。
func (s *Store) GetRetentionPolicy(ctx context.Context, name string) (RetentionPolicy, error) {
	if name == "" {
		name = "default"
	}
	var p RetentionPolicy
	err := s.db.QueryRowContext(ctx,
		`SELECT name, raw_days, summary_days, max_bytes, updated_at FROM retention_policy WHERE name = ?`, name).
		Scan(&p.Name, &p.RawDays, &p.SummaryDays, &p.MaxBytes, &p.UpdatedAt)
	return p, err
}

// DeleteReportArtifactsByKindBefore 删除某一层（raw / derived）中 day 早于 cutoffDay 的 artifact 行。
// cutoffDay 为 "20060102"（UTC 日期），与 report 清理时删除文件的档位口径一致。
func (s *Store) DeleteReportArtifactsByKindBefore(ctx context.Context, kind, cutoffDay string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM report_artifact WHERE kind = ? AND day != '' AND day < ?`, kind, cutoffDay)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteReportArtifactsByPath 删除按路径定位的 artifact 行（总量上限逐文件删档时同步）。
func (s *Store) DeleteReportArtifactsByPath(ctx context.Context, path string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_artifact WHERE path = ?`, path)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteReportsBeforeDay 删除 started_at 日期早于 cutoffDay（"20060102"）的报告主记录。
// 摘要层过期时调用（report 主记录与 derived 摘要同生命周期）。
func (s *Store) DeleteReportsBeforeDay(ctx context.Context, cutoffDay string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM report WHERE substr(started_at, 1, 10) < ?`, dayToISO(cutoffDay))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteReportsOnDay 删除 started_at 落在 day（"20060102"）当天的报告主记录。
// 总量上限删掉某天的 derived 摘要档时调用。
func (s *Store) DeleteReportsOnDay(ctx context.Context, day string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM report WHERE substr(started_at, 1, 10) = ?`, dayToISO(day))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// dayToISO 把 "20060102" 转成 "2006-01-02"（与 started_at 前 10 位同格式）；非 8 位原样返回。
func dayToISO(day string) string {
	if len(day) == 8 {
		return day[0:4] + "-" + day[4:6] + "-" + day[6:8]
	}
	return day
}
