// demo 子命令：P2 本地验证演示。
// 用假取链器把一条假条目从「待识别」推进到「已入库」，
// 覆盖 URL 不变（幂等跳过）/ URL 变化（覆盖 .strm 并记 renewed_at）/ URL 失效（转降级且不删 .strm）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

func runDemo(args []string) error {
	if len(args) == 0 {
		return errors.New("demo: 缺少子命令 run|p3")
	}
	switch args[0] {
	case "p3":
		return runDemoP3(args[1:])
	case "run":
	default:
		return fmt.Errorf("demo: 未知子命令 %q", args[0])
	}
	fs := flag.NewFlagSet("demo run", flag.ExitOnError)
	dbPath := fs.String("db", "", "SQLite 文件路径（默认在临时目录新建）")
	rootDir := fs.String("root", "", "媒体库根目录（默认在临时目录新建）")
	policyStr := fs.String("renew-policy", string(library.RenewExpire), "续期策略 expire|on_invalid")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	policy, err := library.ParseRenewPolicy(*policyStr)
	if err != nil {
		return err
	}

	if *rootDir == "" {
		dir, err := os.MkdirTemp("", "pandanexus-demo-media-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*rootDir = dir
	}
	if *dbPath == "" {
		dir, err := os.MkdirTemp("", "pandanexus-demo-db-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*dbPath = filepath.Join(dir, "demo.db")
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

	// 演示时钟：可推进，便于触发「到期前续期」。
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	const organizeTaskID int64 = 100
	runID := time.Now().UnixNano() % 1000000
	title := fmt.Sprintf("星际穿越-%06d", runID)
	fileID := fmt.Sprintf("f-demo-%06d", runID)
	relPath, err := strm.MovieRelPath("科幻", title, 2014, 0, "1080p")
	if err != nil {
		return err
	}
	urlV1 := fmt.Sprintf("https://cdn.example.invalid/p115/%s/v1?t=1&sign=aaa", fileID)
	urlV2 := fmt.Sprintf("https://cdn.example.invalid/p115/%s/v2?t=2&sign=bbb", fileID)

	fake := linkprovider.NewFake(linkprovider.FakeScript{
		URL: urlV1, ExpireAt: now.Add(15 * time.Minute),
	})
	svc, err := library.NewService(st, fake, library.Config{
		Root:        *rootDir,
		RenewPolicy: policy,
		RenewSkew:   10 * time.Minute,
		Now:         clock,
	})
	if err != nil {
		return err
	}

	itemID, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: title, Year: 2014,
		P115FileID: fileID, P115Path: "/电影/科幻/" + title + " (2014)/" + title + " (2014) - 1080p.mkv",
		StrmRelPath: relPath, Category: "科幻",
	})
	if err != nil {
		return err
	}
	fmt.Printf("数据目录: %s\n", *dbPath)
	fmt.Printf("媒体库根目录: %s\n", *rootDir)
	fmt.Printf("续期策略: %s\n", policy)
	fmt.Printf("1) 建条目: id=%d state=%s\n", itemID, library.StatePendingIdentify)

	// 状态机逐级单向推进：待识别 → 已识别 → 已整理 → 已刮削。
	for _, to := range []string{library.StateIdentified, library.StateOrganized, library.StateScraped} {
		if err := svc.Advance(ctx, itemID, to); err != nil {
			return err
		}
	}
	m, err := st.GetMediaItem(ctx, itemID)
	if err != nil {
		return err
	}
	fmt.Printf("2) 状态推进: %s → %s\n", library.StatePendingIdentify, m.State)

	// 入库：已刮削 → 已入库（写 .strm + strm_link + library_index_task）。
	idx, err := svc.Index(ctx, itemID, organizeTaskID)
	if err != nil {
		return err
	}
	strmPath := filepath.Join(*rootDir, filepath.FromSlash(relPath))
	bodyAfterV1, err := os.ReadFile(strmPath)
	if err != nil {
		return err
	}
	fmt.Printf("3) 入库: state=%s written=%v task_idem=%s url_hash=%s\n",
		idx.State, idx.Written, idx.IdemKey, shortHash(idx.URLHash))
	fmt.Printf("   生成 .strm: %s (内容=%s)\n", strmPath, trimNL(string(bodyAfterV1)))

	// 情形一：URL 不变 → 幂等跳过。
	now = now.Add(6 * time.Minute) // 距过期 9m，进入到期前 10m 续期窗口
	fake.SetFile(fileID, linkprovider.FakeScript{URL: urlV1, ExpireAt: now.Add(15 * time.Minute)})
	res1, err := demoMaintain(ctx, svc, policy, itemID)
	if err != nil {
		return err
	}
	fmt.Printf("4) 情形一（URL 不变）: action=%s written=%v url_hash=%s\n",
		res1.Action, res1.Written, shortHash(res1.URLHash))

	// 情形二：URL 变化 → 原子覆盖 .strm 并记 renewed_at。
	now = now.Add(6 * time.Minute) // 再次进入续期窗口
	fake.SetFile(fileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: now.Add(15 * time.Minute)})
	res2, err := demoMaintain(ctx, svc, policy, itemID)
	if err != nil {
		return err
	}
	bodyAfterV2, err := os.ReadFile(strmPath)
	if err != nil {
		return err
	}
	fmt.Printf("5) 情形二（URL 变化）: action=%s written=%v renewed_at=%s url_hash=%s\n",
		res2.Action, res2.Written, res2.RenewedAt, shortHash(res2.URLHash))
	fmt.Printf("   .strm 已覆盖: %s\n", trimNL(string(bodyAfterV2)))

	// 幂等键复核：同一组织任务重复触发只更新同一行，不新增行。
	idx2, err := svc.Index(ctx, itemID, organizeTaskID)
	if err != nil {
		return err
	}
	rows, err := st.CountLibraryIndexTasks(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("6) 幂等键复核: idem=%s created=%v task_id=%d rows=%d\n",
		idx2.IdemKey, idx2.TaskCreated, idx2.TaskID, rows)

	// 情形三：URL 失效（403 → link_invalid）→ 已入库 转 降级，且不自动删除 .strm。
	fake.SetFile(fileID, linkprovider.FakeScript{Status: 403, Body: "forbidden"})
	res3, err := svc.Refresh(ctx, itemID)
	if err != nil {
		return err
	}
	kept, statErr := os.ReadFile(strmPath)
	keptNote := "保留"
	if statErr != nil {
		keptNote = "丢失(err=" + statErr.Error() + ")"
	}
	fmt.Printf("7) 情形三（URL 失效 403）: action=%s state=%s failure_kind=%s .strm=%s(%s)\n",
		res3.Action, res3.State, res3.FailureKind, keptNote, trimNL(string(kept)))
	return nil
}

// demoMaintain 按续期策略选择触发路径：
//   - expire：推进时钟进入续期窗口后走 Renew（定时续期分支）；
//   - on_invalid：不做定时续期，走 Refresh（失效时重取分支）。
func demoMaintain(ctx context.Context, svc *library.Service, policy library.RenewPolicy, itemID int64) (library.RenewResult, error) {
	if policy == library.RenewOnInvalid {
		return svc.Refresh(ctx, itemID)
	}
	return svc.Renew(ctx, itemID)
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
