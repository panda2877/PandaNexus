package store

import "testing"

// 批量入库候选：只返回「已刮削 + 有 pickcode + 有 .strm 相对路径」的条目（W-13）。
// 缺 pickcode 的条目必须被排除——否则 library.Index 会退化成取 115 直链。
func TestListItemsReadyToIndexFilters(t *testing.T) {
	st, ctx := newTestStore(t)

	insert := func(m MediaItem) int64 {
		t.Helper()
		id, err := st.InsertMediaItem(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	want := insert(MediaItem{Kind: "movie", Title: "候选", State: "已刮削",
		P115Pickcode: "pc-1", StrmRelPath: "电影/候选.strm"})
	insert(MediaItem{Kind: "movie", Title: "无 pickcode", State: "已刮削",
		StrmRelPath: "电影/无 pickcode.strm"})
	insert(MediaItem{Kind: "movie", Title: "无路径", State: "已刮削", P115Pickcode: "pc-2"})
	insert(MediaItem{Kind: "movie", Title: "已入库", State: "已入库",
		P115Pickcode: "pc-3", StrmRelPath: "电影/已入库.strm"})
	insert(MediaItem{Kind: "movie", Title: "已整理", State: "已整理",
		P115Pickcode: "pc-4", StrmRelPath: "电影/已整理.strm"})

	items, err := st.ListItemsReadyToIndex(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != want {
		t.Fatalf("候选 = %+v，期望只有 id=%d", items, want)
	}
	if items[0].P115Pickcode != "pc-1" || items[0].StrmRelPath != "电影/候选.strm" {
		t.Errorf("候选字段不对: %+v", items[0])
	}

	if n, err := st.CountItemsReadyToIndex(ctx); err != nil || n != 1 {
		t.Errorf("候选计数 = %d err=%v，期望 1", n, err)
	}
	if n, err := st.CountScrapedItemsMissingPickcode(ctx); err != nil || n != 1 {
		t.Errorf("缺 pickcode 计数 = %d err=%v，期望 1", n, err)
	}
	if n, err := st.CountScrapedItemsMissingStrmPath(ctx); err != nil || n != 1 {
		t.Errorf("缺 .strm 路径计数 = %d err=%v，期望 1", n, err)
	}

	// limit 生效（0 = 不限）
	insert(MediaItem{Kind: "movie", Title: "候选 2", State: "已刮削",
		P115Pickcode: "pc-5", StrmRelPath: "电影/候选 2.strm"})
	items, err = st.ListItemsReadyToIndex(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Errorf("limit=1 应只返回 1 条，得到 %d", len(items))
	}
	items, err = st.ListItemsReadyToIndex(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Errorf("limit=0 应返回全部候选，得到 %d", len(items))
	}
}
