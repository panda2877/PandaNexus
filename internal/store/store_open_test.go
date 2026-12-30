package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// V-5d 回归：快速连续重启时 PRAGMA journal_mode=WAL 报 database is locked (5)。
// 修法 = pragma 顺序（busy_timeout 在最前） + 锁冲突短重试。

func TestPragmasBusyTimeoutFirst(t *testing.T) {
	idx := func(sub string) int {
		for i, p := range pragmas {
			if strings.Contains(p, sub) {
				return i
			}
		}
		return -1
	}
	bt := idx("PRAGMA busy_timeout=")
	jm := idx("PRAGMA journal_mode=WAL")
	if bt < 0 || jm < 0 {
		t.Fatalf("pragma 列表缺 busy_timeout 或 journal_mode: %v", pragmas)
	}
	if bt != 0 {
		t.Fatalf("busy_timeout 必须在首位（任何可能等锁的语句之前）: %v", pragmas)
	}
	if bt > jm {
		t.Fatalf("busy_timeout(%d) 必须排在 journal_mode(%d) 之前: %v", bt, jm, pragmas)
	}
	// 其它会碰库文件的 pragma 也都应排在 busy_timeout 之后。
	for _, want := range []string{"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA synchronous=NORMAL"} {
		if i := idx(want); i <= bt {
			t.Fatalf("%q 应排在 busy_timeout 之后: %v", want, pragmas)
		}
	}
}

func TestIsSQLiteLockError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("database is locked (5) (SQLITE_BUSY)"), true},
		{errors.New("database table is locked (6) (SQLITE_LOCKED)"), true},
		{errors.New("no such table: t"), false},
		{errors.New("disk I/O error"), false},
	}
	for _, c := range cases {
		if got := isSQLiteLockError(c.err); got != c.want {
			t.Errorf("isSQLiteLockError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// newRollbackModeDB 建一个非 WAL（delete 日志模式）的库，让 journal_mode=WAL 真的需要抢写锁。
func newRollbackModeDB(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "locked.db")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if strings.EqualFold(mode, "wal") {
		t.Fatalf("测试前置失败：期望 delete 日志模式，实为 %q", mode)
	}
	return p
}

// holdWriteLock 用独立连接开事务并写一行，持有写锁。
func holdWriteLock(t *testing.T, path string) (*sql.DB, *sql.Tx) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	// 第一条写语句把 deferred 事务升级为写锁（持有到 Rollback/Commit）。
	if _, err := tx.Exec(`INSERT INTO t (v) VALUES ('hold')`); err != nil {
		tx.Rollback()
		db.Close()
		t.Fatal(err)
	}
	return db, tx
}

// 行为断言：另一连接持写锁时，Open 不会立刻被 SQLITE_BUSY 打死，而是等锁释放后成功。
func TestOpenWaitsForHeldWriteLock(t *testing.T) {
	path := newRollbackModeDB(t)
	holder, tx := holdWriteLock(t, path)
	defer holder.Close()

	type result struct {
		st      *Store
		err     error
		elapsed time.Duration
	}
	started := make(chan struct{})
	done := make(chan result, 1)
	go func() {
		close(started)
		t0 := time.Now()
		st, err := Open(path)
		done <- result{st, err, time.Since(t0)}
	}()
	<-started
	// 让 Open 先撞上持锁状态若干次重试。
	time.Sleep(300 * time.Millisecond)
	if err := tx.Rollback(); err != nil {
		t.Fatalf("释放写锁失败: %v", err)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("锁释放后 Open 应成功，却失败: %v (elapsed=%s)", res.err, res.elapsed)
	}
	defer res.st.Close()
	if res.elapsed < 200*time.Millisecond {
		t.Fatalf("Open 应在锁上等待（而非立刻失败或以锁不冲突的方式通过）: elapsed=%s", res.elapsed)
	}
	// 打开后即可正常读写。
	ctx := context.Background()
	if err := res.st.Migrate(ctx); err != nil {
		t.Fatalf("Open 后 Migrate 失败: %v", err)
	}
}

// 行为断言：锁一直不释放时，Open 在总窗口耗尽后返回清晰错误（不挂死、不静默）。
func TestOpenLockNeverReleasedFailsClear(t *testing.T) {
	old := defaultPragmaRetry
	defaultPragmaRetry = retryPolicy{window: 300 * time.Millisecond, baseDelay: 20 * time.Millisecond, maxDelay: 50 * time.Millisecond}
	defer func() { defaultPragmaRetry = old }()

	path := newRollbackModeDB(t)
	holder, tx := holdWriteLock(t, path)
	defer holder.Close()
	defer tx.Rollback()

	t0 := time.Now()
	st, err := Open(path)
	elapsed := time.Since(t0)
	if err == nil {
		st.Close()
		t.Fatal("写锁一直持有，Open 不应成功")
	}
	if st != nil {
		st.Close()
		t.Fatalf("Open 失败时应返回 nil Store, got %v", st)
	}
	msg := err.Error()
	if !strings.Contains(msg, `store: pragma "PRAGMA journal_mode=WAL;"`) {
		t.Fatalf("错误应保留 store: pragma 前缀: %v", err)
	}
	if !strings.Contains(msg, "SQLITE_BUSY") && !strings.Contains(msg, "database is locked") {
		t.Fatalf("错误应包含 SQLite 锁冲突原文: %v", err)
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("应在窗口耗尽后才失败: elapsed=%s", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("不应挂死或远超窗口: elapsed=%s, err=%v", elapsed, err)
	}
}

func TestExecPragmaRetryBehavior(t *testing.T) {
	busy := errors.New("database is locked (5) (SQLITE_BUSY)")
	other := errors.New("no such table: foo")
	pol := retryPolicy{window: 80 * time.Millisecond, baseDelay: 5 * time.Millisecond, maxDelay: 20 * time.Millisecond}

	t.Run("非锁错误立即返回只试一次", func(t *testing.T) {
		attempts := 0
		err := execPragmaWith(context.Background(), "PRAGMA x;", pol, func(context.Context, string) error {
			attempts++
			return other
		})
		if attempts != 1 {
			t.Fatalf("非锁错误不应重试，attempts=%d", attempts)
		}
		if !errors.Is(err, other) {
			t.Fatalf("应 wrap 原始错误: %v", err)
		}
		if !strings.Contains(err.Error(), `store: pragma "PRAGMA x;"`) {
			t.Fatalf("应保留 store: pragma %%q 前缀: %v", err)
		}
	})

	t.Run("锁冲突后重试成功且间隔递增", func(t *testing.T) {
		attempts := 0
		t0 := time.Now()
		err := execPragmaWith(context.Background(), "PRAGMA journal_mode=WAL;", pol, func(context.Context, string) error {
			attempts++
			if attempts < 4 {
				return busy
			}
			return nil
		})
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("第 4 次应成功，却报错: %v", err)
		}
		if attempts != 4 {
			t.Fatalf("期望 4 次尝试，实为 %d", attempts)
		}
		// 退避 5ms + 10ms + 20ms = 35ms（留一点调度容差）。
		if elapsed < 30*time.Millisecond {
			t.Fatalf("应经历递增退避再成功: elapsed=%s", elapsed)
		}
	})

	t.Run("锁一直冲突则窗口耗尽返回最后错误", func(t *testing.T) {
		attempts := 0
		t0 := time.Now()
		err := execPragmaWith(context.Background(), "PRAGMA journal_mode=WAL;", pol, func(context.Context, string) error {
			attempts++
			return busy
		})
		elapsed := time.Since(t0)
		if err == nil {
			t.Fatal("窗口耗尽应返回错误")
		}
		if attempts < 2 {
			t.Fatalf("窗口内应至少重试一次，attempts=%d", attempts)
		}
		if elapsed < pol.window {
			t.Fatalf("应等满窗口才放弃: elapsed=%s window=%s", elapsed, pol.window)
		}
		if elapsed > pol.window+2*time.Second {
			t.Fatalf("窗口外等待过长: elapsed=%s", elapsed)
		}
		if !errors.Is(err, busy) {
			t.Fatalf("应 wrap 最后一次锁冲突错误: %v", err)
		}
		if !strings.Contains(err.Error(), `store: pragma "PRAGMA journal_mode=WAL;"`) {
			t.Fatalf("应保留 store: pragma 前缀: %v", err)
		}
	})

	t.Run("context 取消立即退出", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pol2 := retryPolicy{window: 5 * time.Second, baseDelay: 300 * time.Millisecond, maxDelay: 300 * time.Millisecond}
		attempts := 0
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		t0 := time.Now()
		err := execPragmaWith(ctx, "PRAGMA journal_mode=WAL;", pol2, func(context.Context, string) error {
			attempts++
			return busy
		})
		elapsed := time.Since(t0)
		if err == nil {
			t.Fatal("ctx 取消应返回错误")
		}
		if !errors.Is(err, busy) {
			t.Fatalf("应 wrap 最后一次锁冲突错误: %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("ctx 取消后应立即返回: elapsed=%s", elapsed)
		}
		if attempts < 1 {
			t.Fatal("应至少尝试过一次")
		}
	})
}
