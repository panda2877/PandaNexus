package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/probe"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
	"pandanexus/internal/transfer"
)

// runLibrary 是 BR-5 入库/换链的运维子命令（配置 + 已绑定的 115 凭据 + 真实取链）。
func runLibrary(args []string) error {
	fs := flag.NewFlagSet("library", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "index", "index | show | reset | refresh | play | probe")
	pickcode := fs.String("pickcode", "", "115 pickcode（必填）")
	ua := fs.String("ua", "", "模拟播放器 UA（play/probe 用，缺省用已学习的 PlayerUA）")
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
		triggerEmbyRefresh(ctx, cfg, item)
	case "reset":
		if rerr := svc.ResetToRedirect(ctx, item.ID); rerr != nil {
			return rerr
		}
		fmt.Printf("已复位为 302 换链地址: item=%d\n", item.ID)
	case "refresh":
		res, rerr := svc.Refresh(ctx, item.ID)
		if rerr != nil {
			return fmt.Errorf("refresh: %w", rerr)
		}
		fmt.Printf("刷新完成: action=%s state=%s written=%v url_changed=%v failure=%q expire_at=%v\n",
			res.Action, res.State, res.Written, res.URLChanged, res.FailureKind, res.ExpireAt)
	case "play":
		useUA := *ua
		if useUA == "" {
			if l, lerr := st.GetStrmLink(ctx, item.ID); lerr == nil && l.PlayerUA != "" {
				useUA = l.PlayerUA
			}
		}
		if useUA == "" {
			useUA = cfg.Playback.DefaultUA
		}
		t, perr := svc.ResolveRedirect(ctx, *pickcode, useUA)
		if perr != nil {
			return fmt.Errorf("play: %w", perr)
		}
		fmt.Printf("302 → mode=%s writeback=%v expire_at=%v\n", t.Mode, t.Writeback, t.ExpireAt)
		fmt.Printf("target(脱敏): %s\n", probe.Mask(t.URL))
	case "check":
		if err := checkStrmLink(ctx, cfg, st, svc, item, *ua); err != nil {
			return err
		}
	case "probe":
		if err := probeStrm(ctx, cfg, st, item, *ua); err != nil {
			return err
		}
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

// triggerEmbyRefresh 在 .strm 写入成功后通知 Emby 扫库（BR-5 §6.1）。
//
// 「已入库」以 .strm 原子写入成功为准，刷新调用失败只影响 Emby 侧的可见延迟：
// 只往 stderr 打一行降级提示，不改入库结果、不改条目状态、不返回错误。
func triggerEmbyRefresh(ctx context.Context, cfg config.Config, item store.MediaItem) {
	if !cfg.Emby.LibraryRefresh {
		return
	}
	if strings.TrimSpace(cfg.Emby.BaseURL) == "" {
		fmt.Fprintf(os.Stderr, "emby 刷新跳过: item=%d pickcode=%s 未配置 emby.base_url\n", item.ID, item.P115Pickcode)
		return
	}
	// 用独立的超时上下文：入库可能已耗尽 CLI 主上下文的 60s 预算，
	// 刷新是入库后的旁路动作，不该因为预算用尽而白跑。
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer rcancel()
	if err := embyclient.New(cfg.Emby.BaseURL, cfg.Emby.APIKey).Refresh(rctx); err != nil {
		fmt.Fprintf(os.Stderr, "emby 刷新失败（降级，不改条目状态）: item=%d pickcode=%s %v\n", item.ID, item.P115Pickcode, err)
		return
	}
	fmt.Printf("emby 刷新已触发: item=%d pickcode=%s\n", item.ID, item.P115Pickcode)
}

// checkStrmLink 探测已存直链（不放取链），把 HTTP 结果归类回写：
// 403/401 → link_invalid（降级）；404/410 → resource_deleted（失效）；超时/5xx → unknown（只记录）。
// 用于 BR-5 步骤 4 的失效演练（B-4.1 / B-4.2）。
func checkStrmLink(ctx context.Context, cfg config.Config, st *store.Store, svc *library.Service, item store.MediaItem, ua string) error {
	l, err := st.GetStrmLink(ctx, item.ID)
	if err != nil {
		return err
	}
	useUA := ua
	if useUA == "" {
		useUA = l.PlayerUA
	}
	if useUA == "" {
		useUA = cfg.Playback.DefaultUA
	}
	opts := probe.DefaultOptions()
	opts.UA = useUA
	opts.NoFollow = true
	r := probe.ProbeURL(ctx, l.URL, opts)
	fmt.Printf("check: mode=%s status=%d verdict=%s\n", l.Mode, r.Status, r.Verdict())
	if r.Playable() {
		if uerr := st.UpdateStrmLinkCheck(ctx, item.ID, "ok", "", ""); uerr != nil {
			return uerr
		}
		fmt.Println("check: 可拉流，状态不变")
		return nil
	}
	var cause error
	if r.Status >= 400 {
		cause = &linkprovider.FetchError{Status: r.Status, Body: r.BodyPrefix}
	} else {
		cause = errors.New("probe failed: " + r.Err)
	}
	kind, rerr := svc.RecordFailure(ctx, item.ID, cause)
	if rerr != nil {
		return rerr
	}
	fmt.Printf("check: failure_kind=%s\n", kind)
	if kind == strm.FailureUnknown {
		fmt.Println("check: unknown → 不迁状态（下轮重试）")
		return nil
	}
	if derr := svc.Degrade(ctx, item.ID, kind); derr != nil {
		fmt.Printf("check: 状态迁移未执行（%v）\n", derr)
		return nil
	}
	m2, gerr := st.GetMediaItem(ctx, item.ID)
	if gerr == nil {
		fmt.Printf("check: 条目状态 → %s\n", m2.State)
	}
	return nil
}

// probeStrm 模拟播放器拉取 .strm 里的地址（不跟 302）：打印状态码，用于失效演练判定。
func probeStrm(ctx context.Context, cfg config.Config, st *store.Store, item store.MediaItem, ua string) error {
	p := filepath.Join(cfg.Media.Root, item.StrmRelPath)
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(string(b))
	if ua == "" {
		if l, lerr := st.GetStrmLink(ctx, item.ID); lerr == nil && l.PlayerUA != "" {
			ua = l.PlayerUA
		}
	}
	if ua == "" {
		ua = cfg.Playback.DefaultUA
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Range", "bytes=0-0")
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	fmt.Printf("probe: ua=%q status=%d location=%s\n", ua, resp.StatusCode, probe.Mask(resp.Header.Get("Location")))
	fmt.Printf("probe: accept-ranges=%q content-range=%q\n", resp.Header.Get("Accept-Ranges"), resp.Header.Get("Content-Range"))
	return nil
}
