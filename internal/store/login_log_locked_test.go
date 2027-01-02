package store

import (
	"path/filepath"
	"testing"
	"time"
)

// TestLoginLogLockedMigrationAndQueries 验证旧结构 login_log（无 locked 列）迁移补列幂等，
// 且锁定拒绝记录不参与失败次数与锁定起点计算，ListLoginLogs 正确回填 Locked。
func TestLoginLogLockedMigrationAndQueries(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 手工建旧版 login_log 表（无 locked 列），模拟历史库文件。
	if _, err := st.db.ExecContext(ctx, `CREATE TABLE login_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    username   TEXT    NOT NULL DEFAULT '',
    ip         TEXT    NOT NULL DEFAULT '',
    ua         TEXT    NOT NULL DEFAULT '',
    ok         INTEGER NOT NULL DEFAULT 0,
    created_at TEXT    NOT NULL
)`); err != nil {
		t.Fatal(err)
	}
	legacyTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO login_log (username, ip, ua, ok, created_at) VALUES (?, ?, ?, 0, ?)`,
		"panda", "10.0.0.1", "legacy-ua", legacyTS.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// 连续执行两次 Migrate，验证 hasColumn 分支幂等不报错。
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	has, err := st.hasColumn(ctx, "login_log", "locked")
	if err != nil || !has {
		t.Fatalf("hasColumn(login_log, locked)=%v err=%v", has, err)
	}

	// 历史行默认 locked=0。
	logs, err := st.ListLoginLogs(ctx, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("ListLoginLogs=%v err=%v", logs, err)
	}
	if logs[0].Locked || logs[0].OK || logs[0].UA != "legacy-ua" {
		t.Fatalf("legacy row mismatch: %+v", logs[0])
	}

	// 写入真实错密、锁定拒绝、成功登录，以及 OK=true+Locked=true 兜底校验。
	t1 := legacyTS.Add(1 * time.Minute)
	t2 := legacyTS.Add(2 * time.Minute)
	t3 := legacyTS.Add(3 * time.Minute)
	entries := []LoginLog{
		{Username: "panda", IP: "10.0.0.1", UA: "real-fail", OK: false, Locked: false, CreatedAt: t1.Format(time.RFC3339Nano)},
		{Username: "panda", IP: "10.0.0.2", UA: "locked-reject", OK: false, Locked: true, CreatedAt: t2.Format(time.RFC3339Nano)},
		{Username: "panda", IP: "10.0.0.1", UA: "login-ok", OK: true, Locked: false, CreatedAt: t3.Format(time.RFC3339Nano)},
		{Username: "panda", IP: "10.0.0.3", UA: "ok-with-locked-flag", OK: true, Locked: true, CreatedAt: t3.Add(time.Second).Format(time.RFC3339Nano)},
	}
	for _, e := range entries {
		if err := st.InsertLoginLog(ctx, e); err != nil {
			t.Fatalf("InsertLoginLog(%s): %v", e.UA, err)
		}
	}

	logs, err = st.ListLoginLogs(ctx, 10)
	if err != nil || len(logs) != 5 {
		t.Fatalf("ListLoginLogs len=%d err=%v", len(logs), err)
	}
	byUA := map[string]LoginLog{}
	for _, l := range logs {
		byUA[l.UA] = l
	}
	if l := byUA["real-fail"]; l.OK || l.Locked {
		t.Fatalf("real-fail flags wrong: %+v", l)
	}
	if l := byUA["locked-reject"]; l.OK || !l.Locked {
		t.Fatalf("locked-reject flags wrong: %+v", l)
	}
	if l := byUA["login-ok"]; !l.OK || l.Locked {
		t.Fatalf("login-ok flags wrong: %+v", l)
	}
	if l := byUA["ok-with-locked-flag"]; !l.OK || l.Locked {
		t.Fatalf("ok-with-locked-flag should coerce Locked=false: %+v", l)
	}

	// 失败计数只包含 legacyTS 与 t1 两条真实错密，不含 t2 锁定拒绝。
	n, err := st.CountRecentLoginFailures(ctx, "panda", "10.0.0.99", legacyTS.Add(-time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("CountRecentLoginFailures n=%d err=%v, want 2", n, err)
	}

	// 锁定起点取最近一条真实错密 t1，而不是更晚的 t2/t3。
	last, ok, err := st.LatestLoginFailureAt(ctx, "panda", "10.0.0.99")
	if err != nil || !ok {
		t.Fatalf("LatestLoginFailureAt ok=%v err=%v", ok, err)
	}
	if !last.Equal(t1) {
		t.Fatalf("LatestLoginFailureAt=%v, want %v", last, t1)
	}
}
