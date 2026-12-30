package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/organize"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// runProbeRollback 把误整理/未识别文件从媒体库移回待整理目录（仅 115 数据回滚用）。
func runProbeRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "配置文件路径")
	apply := fs.Bool("apply", false, "真正执行移动（默认 dry-run 只打印）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	kr, err := transfer.LoadOrCreateKeyring(filepath.Join(cfg.Data.Dir, "keyring"))
	if err != nil {
		return err
	}
	cred := transfer.NewCredStore(kr, st)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	pickCID := func(key string) string {
		raw, _ := st.GetSetting(ctx, key)
		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(raw, "{") {
			var v struct {
				CID string `json:"cid"`
			}
			if json.Unmarshal([]byte(raw), &v) == nil {
				return strings.TrimSpace(v.CID)
			}
		}
		return raw
	}
	inboxCID := pickCID("netdisk.p115.dir.inbox")
	libraryCID := pickCID("netdisk.p115.dir.library")
	if inboxCID == "" {
		inboxCID = cfg.Netdisk.P115OrganizeCID
	}
	if inboxCID == "" || inboxCID == "0" {
		return fmt.Errorf("待整理目录 cid 未配置")
	}
	inboxDir := strings.TrimSpace(cfg.Organize.InboxDir)
	if inboxDir == "" {
		inboxDir = "待整理"
	}
	mover := organize.NewP115Mover(organize.P115MoverConfig{
		Cookies: func(ctx context.Context) (string, error) {
			return cred.GetCookie(ctx, "p115")
		},
		InboxDir:   inboxDir,
		InboxCID:   inboxCID,
		LibraryCID: libraryCID,
	})
	relInbox := func(src string) string {
		s := strings.TrimPrefix(src, "/")
		if strings.HasPrefix(s, inboxDir+"/") {
			s = strings.TrimPrefix(s, inboxDir+"/")
		}
		return s
	}
	n, fail := 0, 0
	// 1) done 任务：实际文件可能在 target_path（重命名成功），也可能保留原名在 target 同目录（重名 move 未覆盖）。
	tasks, err := st.ListOrganizeTasks(ctx, 1000)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.State != organize.StateDone || strings.TrimSpace(t.TargetPath) == "" {
			continue
		}
		tgt := strings.TrimPrefix(t.TargetPath, "/")
		dir := path.Dir(tgt)
		cands := []string{path.Base(tgt), path.Base(t.SrcPath)}
		dst := relInbox(t.SrcPath)
		if !*apply {
			fmt.Printf("dry-run done: [%s] %v -> %s/%s\n", dir, cands, inboxDir, dst)
			n++
			continue
		}
		skipped, err := mover.MoveFromLibraryToInbox(ctx, dir, dst, cands)
		if err != nil {
			fmt.Printf("FAIL done %s -> %s: %v\n", tgt, dst, err)
			fail++
			continue
		}
		fmt.Printf("moved(skipped=%v): %s -> %s/%s\n", skipped, dir, inboxDir, dst)
		n++
		time.Sleep(2 * time.Second)
	}
	// 2) unmatched：文件被移到 未识别/<原名>，移回原路径。
	unmatched, err := st.ListUnmatchedItems(ctx, true, 1000)
	if err != nil {
		return err
	}
	for _, u := range unmatched {
		dst := relInbox(u.SrcPath)
		cands := []string{path.Base(u.SrcPath)}
		if !*apply {
			fmt.Printf("dry-run unmatched: [未识别] %v -> %s/%s\n", cands, inboxDir, dst)
			n++
			continue
		}
		skipped, err := mover.MoveFromLibraryToInbox(ctx, "未识别", dst, cands)
		if err != nil {
			fmt.Printf("FAIL unmatched %s: %v\n", u.SrcPath, err)
			fail++
			continue
		}
		fmt.Printf("moved(skipped=%v): 未识别/%s -> %s/%s\n", skipped, path.Base(u.SrcPath), inboxDir, dst)
		n++
		time.Sleep(2 * time.Second)
	}
	fmt.Printf("total=%d fail=%d\n", n, fail)
	return nil
}
