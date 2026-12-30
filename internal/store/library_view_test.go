package store

import (
	"fmt"
	"testing"
)

// 库视图聚合：总数、状态分布、分类分布（空分类归「未分类」）、最近新增。
func TestLibraryViewAggregates(t *testing.T) {
	st, ctx := newTestStore(t)

	items := []MediaItem{
		{Kind: "movie", Title: "星际穿越", Year: 2014, Category: "科幻", State: "已入库",
			P115FileID: "f-1", P115Pickcode: "pc-1", StrmRelPath: "电影/科幻/星际穿越 (2014)/星际穿越 (2014).strm"},
		{Kind: "movie", Title: "流浪地球", Year: 2019, Category: "科幻", State: "降级",
			P115FileID: "f-2", P115Pickcode: "pc-2"},
		{Kind: "series", Title: "三体", Year: 2023, Category: "剧集", State: "已入库",
			P115FileID: "f-3", P115Pickcode: "pc-3"},
		{Kind: "movie", Title: "未分类样片", Year: 2020, State: "已整理",
			P115FileID: "f-4", P115Pickcode: "pc-4"},
	}
	for _, m := range items {
		if _, err := st.InsertMediaItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	total, err := st.CountMediaItemsTotal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if total != len(items) {
		t.Errorf("总数 = %d，期望 %d", total, len(items))
	}

	byState, err := st.CountMediaItemsByState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if byState["已入库"] != 2 || byState["降级"] != 1 || byState["已整理"] != 1 {
		t.Errorf("状态分布 = %v", byState)
	}

	byCategory, err := st.CountMediaItemsByCategory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if byCategory["科幻"] != 2 || byCategory["剧集"] != 1 {
		t.Errorf("分类分布 = %v", byCategory)
	}
	if byCategory[CategoryUnclassified] != 1 {
		t.Errorf("空分类应归到 %q，实际 %v", CategoryUnclassified, byCategory)
	}

	recent, err := st.ListRecentMediaItems(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 3 {
		t.Fatalf("最近新增 = %d 条，期望 3", len(recent))
	}
	for _, r := range recent {
		if r.CreatedAt == "" {
			t.Errorf("最近新增缺 created_at: %+v", r)
		}
	}
}

// 搜索：命中中文标题，带出链路状态与元数据状态；空关键词返回空列表。
func TestLibraryViewSearch(t *testing.T) {
	st, ctx := newTestStore(t)

	id, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "movie", Title: "星际穿越", Year: 2014, Category: "科幻", State: "已入库",
		P115FileID: "f-1", P115Pickcode: "pc-1",
		StrmRelPath: "电影/科幻/星际穿越 (2014)/星际穿越 (2014).strm",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "movie", Title: "流浪地球", Year: 2019, Category: "科幻", State: "已入库",
		P115FileID: "f-2", P115Pickcode: "pc-2",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertStrmLink(ctx, Link{
		MediaItemID: id, Pickcode: "pc-1", Mode: LinkModeDirect,
		URL: "https://cdn.example.invalid/x", URLHash: "h-1",
		ExpiresAt: "2026-12-30T10:00:00Z", CheckResult: LinkCheckOK,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMetadataTask(ctx, MetadataTask{
		MediaItemID: id, TMDBID: 157336, Kind: "movie", State: "missing", Reason: "TMDB 未命中",
	}); err != nil {
		t.Fatal(err)
	}

	items, err := st.SearchMediaItems(ctx, "星际", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("搜索命中 = %d 条，期望 1：%+v", len(items), items)
	}
	got := items[0]
	if got.Title != "星际穿越" || got.Mode != LinkModeDirect || !got.Writeback {
		t.Errorf("搜索结果 = %+v", got)
	}
	if got.CheckResult != LinkCheckOK || got.ExpiresAt == "" {
		t.Errorf("链路状态未带出：%+v", got)
	}
	if got.MetaState != "missing" || got.MetaReason != "TMDB 未命中" {
		t.Errorf("元数据状态未带出：%+v", got)
	}
	if got.Pickcode != "pc-1" {
		t.Errorf("pickcode = %q", got.Pickcode)
	}

	// 未命中
	if items, err = st.SearchMediaItems(ctx, "不存在", 10); err != nil || len(items) != 0 {
		t.Errorf("未命中应返回空列表：items=%v err=%v", items, err)
	}
	// 空关键词
	if items, err = st.SearchMediaItems(ctx, "  ", 10); err != nil || len(items) != 0 {
		t.Errorf("空关键词应返回空列表且不报错：items=%v err=%v", items, err)
	}
	// 关键词里的 % 不得当通配符
	if items, err = st.SearchMediaItems(ctx, "%", 10); err != nil || len(items) != 0 {
		t.Errorf("%% 不应命中全部：items=%v err=%v", items, err)
	}
}

// 失效可见：按 check_result 分组统计 + 失效条目列表。
func TestLibraryViewInvalidLinks(t *testing.T) {
	st, ctx := newTestStore(t)

	ids := make([]int64, 0, 4)
	for i, res := range []string{LinkCheckOK, LinkCheckLinkInvalid, LinkCheckResourceDeleted, ""} {
		id, err := st.InsertMediaItem(ctx, MediaItem{
			Kind: "movie", Title: fmt.Sprintf("条目 %d", i+1), Year: 2025, Category: "科幻", State: "已入库",
			P115FileID: fmt.Sprintf("f-%d", i+1), P115Pickcode: fmt.Sprintf("pc-%d", i+1),
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if _, err := st.UpsertStrmLink(ctx, Link{
			MediaItemID: id, Pickcode: fmt.Sprintf("pc-%d", i+1), Mode: LinkModeRedirect,
			URL: "https://cdn.example.invalid/x", URLHash: fmt.Sprintf("h-%d", i),
			CheckResult: res,
		}); err != nil {
			t.Fatal(err)
		}
	}

	counts, err := st.CountStrmLinksByCheckResult(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[LinkCheckOK] != 1 || counts[LinkCheckLinkInvalid] != 1 ||
		counts[LinkCheckResourceDeleted] != 1 || counts[""] != 1 {
		t.Errorf("检测结果分组 = %v", counts)
	}

	sum, err := st.SummarizeStrmLinkHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 3 {
		t.Errorf("已检测链路数 = %d，期望 3（空串不算）", sum.Total)
	}
	if sum.Invalid != 2 {
		t.Errorf("失效数 = %d，期望 2", sum.Invalid)
	}
	if sum.Ratio < 0.66 || sum.Ratio > 0.67 {
		t.Errorf("失效比例 = %v，期望 ≈2/3", sum.Ratio)
	}

	invalid, err := st.ListStrmLinksByCheckResult(ctx, LinkCheckLinkInvalid, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(invalid) != 1 || invalid[0].Title != "条目 2" || invalid[0].CheckResult != LinkCheckLinkInvalid {
		t.Fatalf("失效条目列表 = %+v", invalid)
	}
	deleted, err := st.ListStrmLinksByCheckResult(ctx, LinkCheckResourceDeleted, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0].Title != "条目 3" {
		t.Fatalf("资源删除条目列表 = %+v", deleted)
	}
}
