package store

import (
	"database/sql"
	"errors"
	"testing"
)

// TestRetentionPolicyUpsertGet 覆盖 BR-11 retention_policy 落库与读回（按 name upsert，空名落 default）。
func TestRetentionPolicyUpsertGet(t *testing.T) {
	st, ctx := newTestStore(t)

	// 不存在返回 sql.ErrNoRows。
	if _, err := st.GetRetentionPolicy(ctx, "report"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("未写入时应返回 ErrNoRows，得到 %v", err)
	}
	if err := st.UpsertRetentionPolicy(ctx, RetentionPolicy{Name: "report", RawDays: 7, SummaryDays: 90, MaxBytes: 200 << 20}); err != nil {
		t.Fatalf("UpsertRetentionPolicy: %v", err)
	}
	p, err := st.GetRetentionPolicy(ctx, "report")
	if err != nil {
		t.Fatalf("GetRetentionPolicy: %v", err)
	}
	if p.Name != "report" || p.RawDays != 7 || p.SummaryDays != 90 || p.MaxBytes != 200<<20 || p.UpdatedAt == "" {
		t.Fatalf("落库值不对: %+v", p)
	}
	// 覆盖写：同 name 更新而不是新增行。
	if err := st.UpsertRetentionPolicy(ctx, RetentionPolicy{Name: "report", RawDays: 0, SummaryDays: 30, MaxBytes: 4096}); err != nil {
		t.Fatalf("UpsertRetentionPolicy 覆盖: %v", err)
	}
	p2, err := st.GetRetentionPolicy(ctx, "report")
	if err != nil {
		t.Fatal(err)
	}
	if p2.RawDays != 0 || p2.SummaryDays != 30 || p2.MaxBytes != 4096 {
		t.Errorf("覆盖写不对: %+v", p2)
	}
	var n int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM retention_policy WHERE name = 'report'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("同 name 应只有一行，得到 %d", n)
	}
	// 空名落 "default"。
	if err := st.UpsertRetentionPolicy(ctx, RetentionPolicy{RawDays: 1}); err != nil {
		t.Fatal(err)
	}
	pd, err := st.GetRetentionPolicy(ctx, "")
	if err != nil || pd.Name != "default" || pd.RawDays != 1 {
		t.Errorf("空名应落 default: %+v err=%v", pd, err)
	}
}

// TestReportRetentionDeletes 覆盖 BR-11 清理用的 DB 删除方法：
// 按 kind+day 边界删（严格小于，边界当天保留）、按 path 删（总量上限）、按 started_at 日期删 report 主记录。
func TestReportRetentionDeletes(t *testing.T) {
	st, ctx := newTestStore(t)

	seen := map[string]bool{}
	seed := func(id, startedAt, day, kind, path string) {
		t.Helper()
		if !seen[id] {
			seen[id] = true
			if err := st.InsertReport(ctx, Report{ID: id, StartedAt: startedAt, OK: true, SummaryJSON: "{}"}); err != nil {
				t.Fatalf("InsertReport(%s): %v", id, err)
			}
		}
		if err := st.InsertReportArtifact(ctx, id, day, kind, path, 10); err != nil {
			t.Fatalf("InsertReportArtifact(%s): %v", path, err)
		}
	}
	seed("r1", "2026-03-01T12:00:00Z", "20260301", "raw", "/d/raw/20260301.jsonl.gz")
	seed("r1", "", "20260301", "derived", "/d/derived/20260301.json")
	seed("r2", "2026-03-02T12:00:00Z", "20260302", "raw", "/d/raw/20260302.jsonl.gz")
	seed("r2", "", "20260302", "derived", "/d/derived/20260302.json")
	seed("r3", "2026-03-03T12:00:00Z", "20260303", "raw", "/d/raw/20260303.jsonl.gz")
	seed("r3", "", "20260303", "derived", "/d/derived/20260303.json")

	// 边界语义：cutoff = 20260302 → 只删 < 20260302（即 20260301），边界当天保留。
	n, err := st.DeleteReportArtifactsByKindBefore(ctx, "raw", "20260302")
	if err != nil || n != 1 {
		t.Fatalf("DeleteReportArtifactsByKindBefore raw = %d, err=%v，期望 1", n, err)
	}
	// derived 层不受影响（只是 raw 层的 day 列被删，derived 行是独立行）。
	raws, _ := st.ListReportArtifacts(ctx, "", "raw", 100)
	deriveds, _ := st.ListReportArtifacts(ctx, "", "derived", 100)
	if len(raws) != 2 || len(deriveds) != 3 {
		t.Fatalf("kind 隔离不对: raw=%d derived=%d", len(raws), len(deriveds))
	}
	// 再删 derived < 20260303（删 0301 与 0302，保留 0303）。
	n, err = st.DeleteReportArtifactsByKindBefore(ctx, "derived", "20260303")
	if err != nil || n != 2 {
		t.Fatalf("DeleteReportArtifactsByKindBefore derived = %d, err=%v，期望 2", n, err)
	}

	// 按 path 删除（总量上限单文件删档）。
	n, err = st.DeleteReportArtifactsByPath(ctx, "/d/raw/20260302.jsonl.gz")
	if err != nil || n != 1 {
		t.Fatalf("DeleteReportArtifactsByPath = %d, err=%v，期望 1", n, err)
	}
	if n, _ = st.DeleteReportArtifactsByPath(ctx, "/not/exist"); n != 0 {
		t.Errorf("不存在的 path 应删 0 行，得到 %d", n)
	}

	// 按日删 report 主记录（总量上限删 derived 档时用）。
	n, err = st.DeleteReportsOnDay(ctx, "20260303")
	if err != nil || n != 1 {
		t.Fatalf("DeleteReportsOnDay = %d, err=%v，期望 1", n, err)
	}
	// 按 cutoff 日期删 report 主记录（摘要保留期）：cutoff 20260302 → 删 < 20260302 的 r1，保留 r2。
	n, err = st.DeleteReportsBeforeDay(ctx, "20260302")
	if err != nil || n != 1 {
		t.Fatalf("DeleteReportsBeforeDay = %d, err=%v，期望 1", n, err)
	}
	reps, err := st.ListReports(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 1 || reps[0].ID != "r2" {
		t.Errorf("剩余 report 应是 r2: %+v", reps)
	}
}
