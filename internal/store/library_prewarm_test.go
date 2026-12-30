package store

import "testing"

// ListIndexedItemsForPrewarm（BR-5.8 方案 A）只返回「已入库 + 有 .strm 相对路径」的条目：
// 降级/失效/未入库的条目不预热（Emby 侧可能 403/404，白探一次）。
func TestListIndexedItemsForPrewarmFilters(t *testing.T) {
	st, ctx := newTestStore(t)
	insert := func(m MediaItem) int64 {
		t.Helper()
		id, err := st.InsertMediaItem(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	want1 := insert(MediaItem{Kind: "movie", Title: "已入库1", State: "已入库",
		P115Pickcode: "pc-1", StrmRelPath: "电影/已入库1.strm"})
	want2 := insert(MediaItem{Kind: "movie", Title: "已入库2", State: "已入库",
		P115Pickcode: "pc-2", StrmRelPath: "电影/已入库2.strm"})
	insert(MediaItem{Kind: "movie", Title: "降级", State: "降级",
		P115Pickcode: "pc-3", StrmRelPath: "电影/降级.strm"})
	insert(MediaItem{Kind: "movie", Title: "失效", State: "失效",
		P115Pickcode: "pc-4", StrmRelPath: "电影/失效.strm"})
	insert(MediaItem{Kind: "movie", Title: "已刮削", State: "已刮削",
		P115Pickcode: "pc-5", StrmRelPath: "电影/已刮削.strm"})
	insert(MediaItem{Kind: "movie", Title: "已入库无路径", State: "已入库", P115Pickcode: "pc-6"})

	got, err := st.ListIndexedItemsForPrewarm(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != want1 || got[1].ID != want2 {
		t.Fatalf("预热候选 = %+v，期望只有 id=%d,%d", got, want1, want2)
	}
	if got[0].P115Pickcode != "pc-1" || got[0].StrmRelPath != "电影/已入库1.strm" {
		t.Errorf("候选字段不对: %+v", got[0])
	}
	// limit 生效
	got, err = st.ListIndexedItemsForPrewarm(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != want1 {
		t.Errorf("limit=1 应只返回 id=%d，实际 %+v", want1, got)
	}
}
