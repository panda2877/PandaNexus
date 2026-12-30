package store

import (
	"context"
)

// ProxyNodeState 是某个代理节点最近一次探活的结果（BR-7 出网可观测）。
type ProxyNodeState struct {
	Name      string
	GroupName string
	Alive     bool
	LatencyMS int64
	LastCheck string
	Detail    string
}

// UpsertProxyNodeState 写入/更新节点探活状态。
func (s *Store) UpsertProxyNodeState(ctx context.Context, st ProxyNodeState) error {
	alive := 0
	if st.Alive {
		alive = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO proxy_node_state (name, group_name, alive, latency_ms, last_check, detail)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  group_name=excluded.group_name, alive=excluded.alive, latency_ms=excluded.latency_ms,
  last_check=excluded.last_check, detail=excluded.detail`,
		st.Name, st.GroupName, alive, st.LatencyMS, st.LastCheck, st.Detail)
	return err
}

// ListProxyNodeStates 返回节点探活状态（按最近检查时间倒序）。
func (s *Store) ListProxyNodeStates(ctx context.Context, limit int) ([]ProxyNodeState, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT name, group_name, alive, latency_ms, last_check, detail
FROM proxy_node_state ORDER BY last_check DESC, name ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyNodeState
	for rows.Next() {
		var st ProxyNodeState
		var alive int
		if err := rows.Scan(&st.Name, &st.GroupName, &alive, &st.LatencyMS, &st.LastCheck, &st.Detail); err != nil {
			return nil, err
		}
		st.Alive = alive != 0
		out = append(out, st)
	}
	return out, rows.Err()
}

// ProxySwitchLog 是一次节点切换记录。
type ProxySwitchLog struct {
	ID        int64
	GroupName string
	FromNode  string
	ToNode    string
	Reason    string
	CreatedAt string
}

// InsertProxySwitchLog 记录一次节点切换。
func (s *Store) InsertProxySwitchLog(ctx context.Context, l ProxySwitchLog) error {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO proxy_switch_log (group_name, from_node, to_node, reason, created_at)
VALUES (?, ?, ?, ?, ?)`,
		l.GroupName, l.FromNode, l.ToNode, l.Reason, nowRFC())
	if err != nil {
		return err
	}
	l.ID, _ = res.LastInsertId()
	return nil
}

// ListProxySwitchLogs 返回最近的节点切换记录。
func (s *Store) ListProxySwitchLogs(ctx context.Context, limit int) ([]ProxySwitchLog, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, group_name, from_node, to_node, reason, created_at
FROM proxy_switch_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxySwitchLog
	for rows.Next() {
		var l ProxySwitchLog
		if err := rows.Scan(&l.ID, &l.GroupName, &l.FromNode, &l.ToNode, &l.Reason, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
