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
