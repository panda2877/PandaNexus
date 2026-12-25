package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"pandanexus/internal/metadata"
	"pandanexus/internal/organize"
	"pandanexus/internal/store"
)

// 演示用假 TMDB 搜索器（P3 桩：不连网）。
type demoP3Searcher struct{}

func (demoP3Searcher) Search(_ context.Context, query string, _ int, _ string) ([]organize.Candidate, error) {
	switch query {
	case "星际穿越":
		return []organize.Candidate{
			{TMDBID: 157336, Kind: organize.KindMovie, Title: "星际穿越", OriginalTitle: "Interstellar", Year: 2014,
				Language: "en", Country: "US", Genres: []string{"科幻", "冒险"}, Overview: "一支探险队穿越虫洞寻找新家园。"},
			{TMDBID: 999, Kind: organize.KindMovie, Title: "别的片子", Year: 2014},
		}, nil
	case "三体":
		return []organize.Candidate{
			{TMDBID: 12345, Kind: organize.KindSeries, Title: "三体", Year: 2023,
				Language: "zh", Country: "CN", Genres: []string{"科幻"}, Overview: "科学家发现外星文明的故事。"},
		}, nil
	}
	return nil, nil
}

// runDemoP3 演示 P3：整理（BR-3）+ 本地元数据落地（BR-4），全部用假数据离线跑。
func runDemoP3(args []string) error {
	fs := flag.NewFlagSet("demo p3", flag.ExitOnError)
	dbPath := fs.String("db", "", "SQLite 文件路径（默认在临时目录新建）")
	rootDir := fs.String("root", "", "媒体库根目录（默认在临时目录新建）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbPath == "" {
		dir, err := os.MkdirTemp("", "pandanexus-demo-p3-db-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*dbPath = filepath.Join(dir, "demo.db")
	}
	if *rootDir == "" {
		dir, err := os.MkdirTemp("", "pandanexus-demo-p3-media-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*rootDir = dir
	}
	ctx := context.Background()
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}

	// 准备待整理目录里的假资源
	inbox := filepath.Join(*rootDir, "待整理")
	if err := os.MkdirAll(inbox, 0o755); err != nil {
		return err
	}
	names := []string{
		"星际穿越.2014.1080p.BluRay.mkv",
		"三体.S01E03.1080p.WEB-DL.mkv",
		"完全陌生的资源.2020.720p.mkv", // 无候选 → 未识别
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(inbox, name), []byte("fake-media-"+name), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("== P3 演示（离线假数据）==\n库根: %s\n\n", *rootDir)

	orgSvc := organize.NewService(st, demoP3Searcher{}, nil, organize.Config{Root: *rootDir})
	var organized []organize.Result
	for _, name := range names {
		itemID, err := st.InsertMediaItem(ctx, store.MediaItem{P115Path: path.Join("待整理", name)})
		if err != nil {
			return err
		}
		res, err := orgSvc.Organize(ctx, itemID, path.Join("待整理", name))
		if err != nil {
			return err
		}
		organized = append(organized, res)
		fmt.Printf("[整理] %-36s → state=%s", name, res.State)
		if res.TargetRelPath != "" {
			fmt.Printf(" 目标=%s", res.TargetRelPath)
		}
		if res.Category != "" {
			fmt.Printf(" 分类=%s", res.Category)
		}
		if res.Reason != "" {
			fmt.Printf(" 原因=%s", res.Reason)
		}
		fmt.Println()
	}

	// 幂等：同一源重复整理
	if len(organized) > 0 {
		itemID := organized[0].MediaItemID
		again, err := orgSvc.Organize(ctx, itemID, path.Join("待整理", names[0]))
		if err != nil {
			return err
		}
		fmt.Printf("\n[幂等] 重复整理 %s → state=%s reason=%s\n", names[0], again.State, again.Reason)
	}
	nUnmatched, _ := st.CountUnmatchedItems(ctx)
	fmt.Printf("[未识别] unmatched_item=%d（文件在 未识别/ 目录）\n", nUnmatched)
	onlyDeclared, onlyActual := orgSvc.CompareCategories([]string{"欧美", "华语"})
	fmt.Printf("[规则对照] 仅声明未产出=%v 仅实际产出=%v\n", onlyDeclared, onlyActual)

	// BR-4：本地元数据落地（假 TMDB + 假图片字节）
	fakeScraper := &metadata.FakeScraper{Cards: map[int64]metadata.Card{
		157336: {TMDBID: 157336, Kind: "movie", Title: "星际穿越", OriginalTitle: "Interstellar", Year: 2014,
			Overview: "一支探险队穿越虫洞寻找新家园。", Genres: []string{"科幻", "冒险"}, Language: "en", Country: "US",
			Poster: []byte("\xff\xd8POSTER"), Fanart: []byte("\xff\xd8FANART")},
		12345: {TMDBID: 12345, Kind: "series", Title: "三体", Year: 2023, Overview: "科学家发现外星文明的故事。",
			Genres: []string{"科幻"}, Language: "zh", Country: "CN",
			Poster: []byte("\xff\xd8POSTER"), Fanart: []byte("\xff\xd8FANART")},
	}}
	metaSvc := metadata.NewService(st, fakeScraper, metadata.Config{Root: *rootDir})
	fmt.Println()
	for _, r := range organized {
		if r.State != organize.StateDone || r.Match == nil {
			continue
		}
		dirRel := path.Dir(r.TargetRelPath)
		req := metadata.Request{
			MediaItemID: r.MediaItemID, TMDBID: r.Match.TMDBID, Kind: r.Match.Kind, DirRel: dirRel,
			Season: r.Parsed.Season, Episode: r.Parsed.Episode,
		}
		mres, err := metaSvc.Scrape(ctx, req)
		if err != nil {
			return err
		}
		fmt.Printf("[刮削] %-36s → state=%s lang=%s 写入=%v\n", dirRel, mres.State, mres.Lang, mres.Written)
	}

	// 出网不可达：挂起队列 + 只告警一次，恢复后续跑
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "断网测试"})
	netReq := metadata.Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/断网测试"}
	fakeScraper.Err = metadata.ErrNetwork
	r1, err := metaSvc.Scrape(ctx, netReq)
	if err != nil {
		return err
	}
	r2, err := metaSvc.Scrape(ctx, netReq)
	if err != nil {
		return err
	}
	fmt.Printf("\n[出网不可达] 第1次 state=%s 告警=%v 挂起=%v 队列=%d；第2次告警=%v 队列=%d\n",
		r1.State, r1.Alerted, metaSvc.Suspended(), 1, r2.Alerted, len(metaSvc.Queue()))
	fakeScraper.Err = nil
	n, err := metaSvc.Resume(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("[恢复续跑] 处理=%d 挂起=%v 队列=%d\n", n, metaSvc.Suspended(), len(metaSvc.Queue()))

	// 打印最终目录树（简化）
	fmt.Println("\n== 媒体库产出 ==")
	_ = filepath.Walk(*rootDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(*rootDir, p)
		if rel == "." {
			return nil
		}
		if info.IsDir() {
			fmt.Printf("  %s/\n", filepath.ToSlash(rel))
		} else {
			fmt.Printf("  %s\n", filepath.ToSlash(rel))
		}
		return nil
	})
	fmt.Println("\nP3 演示完成（离线假数据；真实 TMDB / 115 移动待 P4）。")
	return nil
}
