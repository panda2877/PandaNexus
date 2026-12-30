package store

import (
	"context"
	"path/filepath"
	"testing"
)

// TestScrapeSummaryReadsAvgAsInteger 回归：AVG(elapsed_ms) 返回 REAL，
// 直接扫进 int64 会报类型错，导致 BR-4 §8 统计（命中次数/平均耗时）恒为 0。
func TestScrapeSummaryReadsAvgAsInteger(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertScrapeStat(ctx, 1, "movie/157336", "zh-CN", true, 1000); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertScrapeStat(ctx, 1, "movie/157336", "zh-CN", true, 2000); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertScrapeStat(ctx, 2, "movie/999", "zh-CN", false, 500); err != nil {
		t.Fatal(err)
	}
	total, hits, avg, err := db.ScrapeSummary(ctx)
	if err != nil {
		t.Fatalf("ScrapeSummary 报错: %v", err)
	}
	if total != 3 || hits != 2 {
		t.Errorf("total/hits = %d/%d, want 3/2", total, hits)
	}
	if avg != 1166 {
		t.Errorf("平均耗时 = %d, want 1166", avg)
	}
}

// TestMetadataMissingKindFilterAndCounts 缺失记录按类型区分（BR-4.4）：
// 过滤只返回该类型，计数按类型分别统计，非法类型统一归入 unknown。
func TestMetadataMissingKindFilterAndCounts(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	item1, err := db.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "星际穿越", Year: 2014})
	if err != nil {
		t.Fatal(err)
	}
	item2, err := db.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "沙丘", Year: 2021})
	if err != nil {
		t.Fatal(err)
	}
	item3, err := db.InsertMediaItem(ctx, MediaItem{Kind: "series", Title: "三体", Year: 2023})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertMetadataMissing(ctx, item1, "tmdb_not_found", MissingKindNotFound); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertMetadataMissing(ctx, item2, "fetch_error: timeout", MissingKindFetchError); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertMetadataMissing(ctx, item3, "write_error: 磁盘只读", MissingKindWriteError); err != nil {
		t.Fatal(err)
	}
	// 非法类型 → 归一为 unknown
	if err := db.InsertMetadataMissing(ctx, item3, "说不清的原因", "bogus_kind"); err != nil {
		t.Fatal(err)
	}

	// 过滤：只返回该类型
	rows, err := db.ListMetadataMissingByKind(ctx, MissingKindNotFound, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("kind=not_found 应返回 1 条，得到 %d 条", len(rows))
	}
	if rows[0].MissingKind != MissingKindNotFound {
		t.Errorf("MissingKind = %q, want %q", rows[0].MissingKind, MissingKindNotFound)
	}
	if rows[0].Title != "星际穿越" {
		t.Errorf("关联到的条目标题 = %q, want 星际穿越", rows[0].Title)
	}

	// 不按类型过滤 → 全部
	rows, err = db.ListMetadataMissingByKind(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Errorf("不按类型过滤应返回 4 条，得到 %d 条", len(rows))
	}

	// 计数：四类各 1 条
	counts, err := db.MissingKindCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range MissingKinds() {
		if counts[k] != 1 {
			t.Errorf("counts[%q] = %d, want 1", k, counts[k])
		}
	}
	n, err := db.CountMetadataMissingByKind(ctx, MissingKindFetchError)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("CountMetadataMissingByKind(fetch_error) = %d, want 1", n)
	}
	n, err = db.CountMetadataMissingByKind(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("CountMetadataMissingByKind(全部) = %d, want 4", n)
	}
}

// TestMigrateAddsMetadataMissingKindColumn 旧库（metadata_missing 无 kind 列）Migrate 后补列可用。
func TestMigrateAddsMetadataMissingKindColumn(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 先按旧版结构建表（无 kind 列），再 Migrate 走「旧库补列」分支。
	if _, err := db.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS metadata_missing (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		media_item_id INTEGER NOT NULL,
		reason        TEXT    NOT NULL DEFAULT '',
		created_at    TEXT    NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx,
		`INSERT INTO metadata_missing (media_item_id, reason, created_at) VALUES (7, 'tmdb_not_found', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	has, err := db.hasColumn(ctx, "metadata_missing", "kind")
	if err != nil {
		t.Fatal(err)
	}
	if !has {
		t.Fatal("旧库 Migrate 后应补上 metadata_missing.kind 列")
	}

	// 旧行 kind 为空 → 计入 unknown
	counts, err := db.MissingKindCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[MissingKindUnknown] != 1 {
		t.Errorf("旧行应计入 unknown，得到 %d", counts[MissingKindUnknown])
	}
	if counts[MissingKindNotFound] != 0 {
		t.Errorf("旧行不应计入 not_found，得到 %d", counts[MissingKindNotFound])
	}

	// 补列后写入带 kind 的新记录可用
	if err := db.InsertMetadataMissing(ctx, 8, "tmdb_not_found", MissingKindNotFound); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListMetadataMissingByKind(ctx, MissingKindNotFound, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].MediaItemID != 8 || rows[0].MissingKind != MissingKindNotFound {
		t.Errorf("补列后按 kind 查询不对: %+v", rows)
	}
}
