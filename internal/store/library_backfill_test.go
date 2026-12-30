package store

import (
	"database/sql"
	"errors"
	"testing"
)

// TestListMediaItemsMissingPickcode 覆盖：只返回缺 pickcode 的条目、带上 target_path、limit 生效。
func TestListMediaItemsMissingPickcode(t *testing.T) {
	st, ctx := newTestStore(t)

	// 待回填：有 done 任务与 target_path。
	id1, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "episode", Title: "坑王驾到", State: "已刮削",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertOrganizeTask(ctx, OrganizeTask{
		MediaItemID: id1, SrcPath: "待整理/a.mp4", State: "done",
		TargetPath: "电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 04/坑王驾到 (2016) - S04E05.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	// 已有 pickcode：不该被返回。
	id2, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "episode", Title: "已有", State: "已入库", P115Pickcode: "pc-existing", P115FileID: "f-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertOrganizeTask(ctx, OrganizeTask{
		MediaItemID: id2, SrcPath: "待整理/b.mp4", State: "done", TargetPath: "电视剧/综艺/b.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	// 无 done 任务：没有 115 侧路径，无从匹配。
	if _, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "episode", Title: "无路径", State: "已识别",
	}); err != nil {
		t.Fatal(err)
	}
	// done 任务但 target_path 为空：同样无从匹配。
	id4, err := st.InsertMediaItem(ctx, MediaItem{Kind: "episode", Title: "空路径", State: "已识别"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertOrganizeTask(ctx, OrganizeTask{
		MediaItemID: id4, SrcPath: "待整理/d.mp4", State: "done", TargetPath: "",
	}); err != nil {
		t.Fatal(err)
	}

	got, err := st.ListMediaItemsMissingPickcode(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("期望只返回 1 条，实际 %d 条: %+v", len(got), got)
	}
	if got[0].MediaItemID != id1 {
		t.Fatalf("返回的条目不对: %+v", got[0])
	}
	wantPath := "电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 04/坑王驾到 (2016) - S04E05.mp4"
	if got[0].TargetPath != wantPath {
		t.Fatalf("target_path 不对: %q", got[0].TargetPath)
	}
	// src_path 也要带出：115 侧文件保留原名，回填时要用它做文件名候选。
	if got[0].SrcPath == "" {
		t.Fatalf("src_path 未带出: %+v", got[0])
	}

	// limit 生效。
	if _, err := st.InsertMediaItem(ctx, MediaItem{Kind: "episode", Title: "第二个", State: "已刮削"}); err != nil {
		t.Fatal(err)
	}
	id6, err := st.InsertMediaItem(ctx, MediaItem{Kind: "episode", Title: "第三个", State: "已刮削"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertOrganizeTask(ctx, OrganizeTask{
		MediaItemID: id6, SrcPath: "待整理/f.mp4", State: "done", TargetPath: "电影/科幻/f.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	limited, err := st.ListMediaItemsMissingPickcode(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 {
		t.Fatalf("limit=1 应只返回 1 条，实际 %d", len(limited))
	}
}

// TestUpdateMediaItemPickcodeAndFileID 覆盖：回填 pickcode 与 file id、不改状态、二次调用不覆盖。
func TestUpdateMediaItemPickcodeAndFileID(t *testing.T) {
	st, ctx := newTestStore(t)

	id, err := st.InsertMediaItem(ctx, MediaItem{
		Kind: "episode", Title: "剧集", State: "已刮削", FailureKind: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	n, err := st.UpdateMediaItemPickcodeAndFileID(ctx, id, "pc-1", "fid-1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("期望更新 1 行，实际 %d", n)
	}
	m, err := st.GetMediaItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.P115Pickcode != "pc-1" || m.P115FileID != "fid-1" {
		t.Fatalf("回填结果不对: %+v", m)
	}
	if m.State != "已刮削" || m.FailureKind != "" {
		t.Fatalf("回填不应改状态: %+v", m)
	}
	// 不应建 strm_link。
	if _, err := st.GetStrmLink(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("回填不应创建 strm_link: %v", err)
	}

	// 已有 pickcode：不再覆盖（返回 0 行）。
	n, err = st.UpdateMediaItemPickcodeAndFileID(ctx, id, "pc-2", "fid-2")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("期望 0 行（已有 pickcode），实际 %d", n)
	}
	m, err = st.GetMediaItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.P115Pickcode != "pc-1" || m.P115FileID != "fid-1" {
		t.Fatalf("不应覆盖已有值: %+v", m)
	}
}

// TestUpdateMediaItemPickcodeAndFileIDFileIDConflict 覆盖：file id 被别的条目占用时不破坏回填。
func TestUpdateMediaItemPickcodeAndFileIDFileIDConflict(t *testing.T) {
	st, ctx := newTestStore(t)

	other, err := st.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "占用者", P115FileID: "fid-x"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.InsertMediaItem(ctx, MediaItem{Kind: "movie", Title: "待回填", State: "已刮削"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMediaItemPickcodeAndFileID(ctx, id, "pc-x", "fid-x"); err != nil {
		t.Fatalf("file id 冲突不应导致回填失败: %v", err)
	}
	m, err := st.GetMediaItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if m.P115Pickcode != "pc-x" {
		t.Fatalf("pickcode 应已写入: %+v", m)
	}
	if m.P115FileID != "" {
		t.Fatalf("被占用的 file id 不应写入: %+v", m)
	}
	om, err := st.GetMediaItem(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if om.P115FileID != "fid-x" {
		t.Fatalf("占用者条目不应被改动: %+v", om)
	}
}
