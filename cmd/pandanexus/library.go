package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/probe"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// runLibrary 是 BR-5 入库/换链的运维子命令（配置 + 已绑定的 115 凭据 + 真实取链）。
func runLibrary(args []string) error {
	fs := flag.NewFlagSet("library", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "index", "index | show | reset")
	pickcode := fs.String("pickcode", "", "115 pickcode（必填）")
	fileID := fs.String("file-id", "", "115 file_id（可选）")
	rel := fs.String("rel", "", "媒体库内 .strm 相对路径（index 必填）")
	title := fs.String("title", "", "片名（新建条目用）")
	year := fs.Int("year", 0, "年份（新建条目用）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*pickcode) == "" {
		return errors.New("library: --pickcode 必填")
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return err
	}

	kr, err := transfer.LoadOrCreateKeyring(filepath.Join(cfg.Data.Dir, "keyring"))
	if err != nil {
		return err
	}
	cred := transfer.NewCredStore(kr, st)
	prov := linkprovider.NewP115Provider(netdisk.NewP115(), func(ctx context.Context) (string, error) {
		return cred.GetCookie(ctx, "p115")
	}, cfg.Playback.DefaultUA)
	svc, err := library.NewService(st, prov, library.Config{
		Root:             cfg.Media.Root,
		PlayBaseURL:      cfg.PlayBaseURL(),
		DefaultUA:        cfg.Playback.DefaultUA,
		DisableWriteback: cfg.Playback.DisableWriteback,
	})
	if err != nil {
		return err
	}

	item, err := st.GetMediaItemByPickcode(ctx, *pickcode)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if *action != "index" {
			return fmt.Errorf("library: 没有 pickcode=%s 的条目（先跑 --action index）", *pickcode)
		}
		if *rel == "" {
			return errors.New("library: 新建条目需要 --rel（媒体库内 .strm 相对路径）")
		}
		t := *title
		if t == "" {
			t = filepath.Base(strings.TrimSuffix(*rel, ".strm"))
		}
		id, ierr := st.InsertMediaItem(ctx, store.MediaItem{
			Kind: "movie", Title: t, Year: *year,
			P115FileID: *fileID, P115Pickcode: *pickcode,
			StrmRelPath: *rel, Category: "", State: library.StateScraped,
		})
		if ierr != nil {
			return ierr
		}
		item, err = st.GetMediaItem(ctx, id)
		if err != nil {
			return err
		}
		fmt.Printf("新建 media_item id=%d title=%q rel=%s\n", item.ID, item.Title, item.StrmRelPath)
	case err != nil:
		return err
	}

	switch *action {
	case "index":
		res, ierr := svc.Index(ctx, item.ID, 0)
		if ierr != nil {
			return fmt.Errorf("入库失败: %w", ierr)
		}
		fmt.Printf("入库完成: item=%d state=%s written=%v url_changed=%v expire_at=%v\n",
			item.ID, res.State, res.Written, res.URLChanged, res.ExpireAt)
	case "reset":
		if rerr := svc.ResetToRedirect(ctx, item.ID); rerr != nil {
			return rerr
		}
		fmt.Printf("已复位为 302 换链地址: item=%d\n", item.ID)
	case "show":
	default:
		return fmt.Errorf("library: 未知 action %q", *action)
	}

	if l, lerr := st.GetStrmLink(ctx, item.ID); lerr == nil {
		fmt.Printf("link: mode=%s pickcode=%s player_ua=%q hits=%d multi_ua=%v expires_at=%q check=%s\n",
			l.Mode, l.Pickcode, l.PlayerUA, l.PlayerUAHits, l.MultiUA, l.ExpiresAt, l.CheckResult)
		fmt.Printf("link url(脱敏): %s\n", probe.Mask(l.URL))
	} else {
		fmt.Printf("link: 无记录（%v）\n", lerr)
	}
	if strings.TrimSpace(item.StrmRelPath) != "" {
		p := filepath.Join(cfg.Media.Root, item.StrmRelPath)
		if b, rerr := os.ReadFile(p); rerr == nil {
			fmt.Printf(".strm(%s): %s\n", item.StrmRelPath, probe.Mask(strings.TrimSpace(string(b))))
		} else {
			fmt.Printf(".strm(%s): 读不到（%v）\n", item.StrmRelPath, rerr)
		}
	}
	return nil
}
