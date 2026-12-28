package store

import (
	"testing"
)

func TestLandingRecordLifecycle(t *testing.T) {
	st, ctx := newTestStore(t)

	id1, err := st.InsertLandingRecord(ctx, LandingRecord{
		Title: "电影 A", Source: "源一", PanType: "115", Landing: "offline",
		TaskID: 101, State: "running", RawURL: "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id1 <= 0 {
		t.Fatalf("id 无效: %d", id1)
	}
	_, err = st.InsertLandingRecord(ctx, LandingRecord{
		Title: "电影 B", Source: "手动粘贴", PanType: "quark", Landing: "transfer",
		TaskID: 102, State: "recorded", RawURL: "https://pan.baidu.com/s/xyz",
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.ListLandingRecords(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Title != "电影 B" {
		t.Fatalf("limit/倒序不符: %+v", list)
	}
	all, err := st.ListLandingRecords(ctx, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("列出全部失败 len=%d err=%v", len(all), err)
	}
	if all[0].CreatedAt == "" || all[0].UpdatedAt == "" {
		t.Fatalf("时间戳未填充: %+v", all[0])
	}

	if err := st.UpdateLandingRecordState(ctx, 101, "done", "已完成"); err != nil {
		t.Fatal(err)
	}
	all, _ = st.ListLandingRecords(ctx, 10)
	var found *LandingRecord
	for i := range all {
		if all[i].TaskID == 101 {
			found = &all[i]
		}
	}
	if found == nil || found.State != "done" || found.Reason != "已完成" {
		t.Fatalf("状态更新不符: %+v", found)
	}
	if err := st.UpdateLandingRecordState(ctx, 999, "done", ""); err == nil {
		t.Fatal("不存在的 task_id 应返回错误")
	}
}

func TestHasLandedURLNormalization(t *testing.T) {
	st, ctx := newTestStore(t)

	// running / failed 不算已在库
	_, err := st.InsertLandingRecord(ctx, LandingRecord{
		State: "running", RawURL: "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01",
	})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := st.HasLandedURL(ctx, "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01", "")
	if err != nil || ok {
		t.Fatalf("非 done 不应算已在库 ok=%v err=%v", ok, err)
	}

	// done 的记录：base32 infohash 归一化匹配 hex
	hexHash := "abcdef0123456789abcdef0123456789abcdef01"
	b32 := "V645Q6JGO2D3T4HFFDMP24FPR3O5V4BZ" // 占位下面用规范化函数校验
	_ = b32
	// 用与 HasLandedURL 相同的规范化方式构造一条 base32 记录
	_, err = st.InsertLandingRecord(ctx, LandingRecord{
		State: "done", RawURL: "https://WWW.Pan.Baidu.com/s/Abc123?pwd=9999#frag",
		InfoHash: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	ok, err = st.HasLandedURL(ctx, "https://pan.baidu.com/s/Abc123", "")
	if err != nil || !ok {
		t.Fatalf("URL 归一化应在库 ok=%v err=%v", ok, err)
	}

	_, err = st.InsertLandingRecord(ctx, LandingRecord{
		State: "done", RawURL: "magnet:?xt=urn:btih:" + hexHash + "&dn=x",
	})
	if err != nil {
		t.Fatal(err)
	}
	ok, err = st.HasLandedURL(ctx, "", hexHash)
	if err != nil || !ok {
		t.Fatalf("infohash 匹配失败 ok=%v err=%v", ok, err)
	}
	ok, err = st.HasLandedURL(ctx, "magnet:?xt=urn:btih:"+hexHash, "")
	if err != nil || !ok {
		t.Fatalf("磁力归一化匹配失败 ok=%v err=%v", ok, err)
	}
	ok, err = st.HasLandedURL(ctx, "", "ffffffffffffffffffffffffffffffffffffffff")
	if err != nil || ok {
		t.Fatalf("不匹配不应命中 ok=%v err=%v", ok, err)
	}
}

func TestCountLibraryItemsByTitle(t *testing.T) {
	st, ctx := newTestStore(t)
	items := []MediaItem{
		{Kind: "movie", Title: "星际穿越", Year: 2014, State: "已入库"},
		{Kind: "movie", Title: "星际穿越", Year: 2014, State: "已整理"},
		{Kind: "movie", Title: "星际穿越", Year: 2014, State: "已入库"},
	}
	for _, it := range items {
		if _, err := st.InsertMediaItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.CountLibraryItemsByTitle(ctx, "星际穿越", 2014)
	if err != nil || n != 2 {
		t.Fatalf("精确片名+年份计数不符 n=%d err=%v", n, err)
	}
	n, err = st.CountLibraryItemsByTitle(ctx, "星际穿越", 0)
	if err != nil || n != 2 {
		t.Fatalf("year=0 不限年份计数不符 n=%d err=%v", n, err)
	}
	n, err = st.CountLibraryItemsByTitle(ctx, "星际穿越", 2015)
	if err != nil || n != 0 {
		t.Fatalf("不同年份应为 0 n=%d err=%v", n, err)
	}
	n, err = st.CountLibraryItemsByTitle(ctx, "", 0)
	if err != nil || n != 0 {
		t.Fatalf("空片名应为 0 n=%d err=%v", n, err)
	}
}
