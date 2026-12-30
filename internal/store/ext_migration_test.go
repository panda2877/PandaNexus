package store

import (
	"context"
	"path/filepath"
	"testing"
)

// BR-12：迁移运行记录生命周期（创建 → 追加校验明细 → 结束）与重开库持久化。
func TestMigrationRunLifecycleAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "migration.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	runID, err := st.CreateMigrationRun(ctx, "precheck", 7, `{"note":"before switch"}`)
	if err != nil {
		t.Fatalf("CreateMigrationRun: %v", err)
	}
	if runID <= 0 {
		t.Fatalf("runID 应为正整数，got %d", runID)
	}
	if err := st.AddMigrationCheck(ctx, runID, "health", "old_env_healthz", "200", "200", "ok", "GET /healthz"); err != nil {
		t.Fatalf("AddMigrationCheck 1: %v", err)
	}
	if err := st.AddMigrationCheck(ctx, runID, "snapshot", "sha_match", "abc123", "abc123", "ok", "baseline sha"); err != nil {
		t.Fatalf("AddMigrationCheck 2: %v", err)
	}

	runs, err := st.ListMigrationRuns(ctx, 10)
	if err != nil {
		t.Fatalf("ListMigrationRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("应有 1 条运行记录，got %d", len(runs))
	}
	r := runs[0]
	if r.ID != runID || r.Phase != "precheck" || r.SnapshotID != 7 || r.Result != "" || r.EndedAt != "" {
		t.Fatalf("初始运行记录不符: %+v", r)
	}
	if r.StartedAt == "" || r.CreatedAt == "" {
		t.Fatalf("started_at/created_at 应已写入: %+v", r)
	}
	if r.DetailJSON != `{"note":"before switch"}` {
		t.Fatalf("detail_json 不符: %q", r.DetailJSON)
	}

	checks, err := st.ListMigrationChecks(ctx, runID)
	if err != nil {
		t.Fatalf("ListMigrationChecks: %v", err)
	}
	if len(checks) != 2 {
		t.Fatalf("应有 2 条校验明细，got %d", len(checks))
	}
	if checks[0].Kind != "health" || checks[0].Name != "old_env_healthz" ||
		checks[0].Expected != "200" || checks[0].Actual != "200" ||
		checks[0].Status != "ok" || checks[0].Detail != "GET /healthz" {
		t.Fatalf("check[0] 不符: %+v", checks[0])
	}
	if checks[1].Name != "sha_match" || checks[1].RunID != runID {
		t.Fatalf("check[1] 不符: %+v", checks[1])
	}
	if checks[0].CreatedAt == "" || checks[1].CreatedAt == "" {
		t.Fatalf("check created_at 应已写入: %+v", checks)
	}

	if err := st.FinishMigrationRun(ctx, runID, "ok", `{"done":true}`); err != nil {
		t.Fatalf("FinishMigrationRun: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// 重开库，数据仍在。
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	runs, err = st2.ListMigrationRuns(ctx, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("重开后运行记录应仍在，got %+v err=%v", runs, err)
	}
	if runs[0].Result != "ok" || runs[0].EndedAt == "" || runs[0].DetailJSON != `{"done":true}` {
		t.Fatalf("结束态未持久化: %+v", runs[0])
	}
	checks, err = st2.ListMigrationChecks(ctx, runID)
	if err != nil || len(checks) != 2 {
		t.Fatalf("重开后校验明细应仍在，got %+v err=%v", checks, err)
	}
}

// BR-12：惰性建表不依赖 schema 迁移；重复调用幂等；未迁移的新库也能直接用。
func TestMigrationTablesLazyCreateIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fresh.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// 注意：不调用 Migrate，直接使用迁移表。
	if runs, err := st.ListMigrationRuns(ctx, 5); err != nil || len(runs) != 0 {
		t.Fatalf("空库 ListMigrationRuns 应为空: runs=%+v err=%v", runs, err)
	}
	runID, err := st.CreateMigrationRun(ctx, "dryrun", 0, "")
	if err != nil {
		t.Fatalf("CreateMigrationRun: %v", err)
	}
	// 重复调用建表路径（幂等）。
	if err := st.AddMigrationCheck(ctx, runID, "path", "mismatch_count", "0", "0", "ok", ""); err != nil {
		t.Fatalf("AddMigrationCheck: %v", err)
	}
	if _, err := st.ListMigrationChecks(ctx, runID); err != nil {
		t.Fatalf("ListMigrationChecks: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if err := st2.Migrate(ctx); err != nil {
		t.Fatalf("已有迁移表后 Migrate 应幂等: %v", err)
	}
	runs, err := st2.ListMigrationRuns(ctx, 10)
	if err != nil || len(runs) != 1 || runs[0].Phase != "dryrun" {
		t.Fatalf("重开未迁移库后运行记录不符: %+v err=%v", runs, err)
	}
}

// BR-12：limit 默认值与按 run 过滤。
func TestMigrationRunsLimitAndChecksFilter(t *testing.T) {
	st, ctx := newTestStore(t)
	var ids []int64
	for i := 0; i < 3; i++ {
		id, err := st.CreateMigrationRun(ctx, "phase", int64(i), "")
		if err != nil {
			t.Fatalf("CreateMigrationRun %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if err := st.AddMigrationCheck(ctx, ids[1], "k", "only-run-2", "", "", "ok", ""); err != nil {
		t.Fatalf("AddMigrationCheck: %v", err)
	}
	runs, err := st.ListMigrationRuns(ctx, 0)
	if err != nil {
		t.Fatalf("ListMigrationRuns: %v", err)
	}
	if len(runs) != 3 || runs[0].ID != ids[2] {
		t.Fatalf("应按 id 倒序返回 3 条: %+v", runs)
	}
	cs, err := st.ListMigrationChecks(ctx, ids[1])
	if err != nil || len(cs) != 1 || cs[0].Name != "only-run-2" {
		t.Fatalf("应按 run_id 过滤校验明细: %+v err=%v", cs, err)
	}
	empty, err := st.ListMigrationChecks(ctx, ids[0])
	if err != nil || len(empty) != 0 {
		t.Fatalf("无明细的 run 应返回空: %+v err=%v", empty, err)
	}
}
