package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/probe"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
	"pandanexus/internal/transfer"
)

// runLibrary 是 BR-5 入库/换链的运维子命令（配置 + 已绑定的 115 凭据 + 真实取链）。
func runLibrary(args []string) error {
	fs := flag.NewFlagSet("library", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "index", "index | show | reset | reset-direct | refresh | play | check | probe | backfill-pickcode | index-batch | baseline-scan | degrade-drill")
	pickcode := fs.String("pickcode", "", "115 pickcode（单条动作必填；reset-direct 可省略表示全部 direct 条目）")
	ua := fs.String("ua", "", "模拟播放器 UA（play/probe 用，缺省用已学习的 PlayerUA）")
	fileID := fs.String("file-id", "", "115 file_id（可选）")
	rel := fs.String("rel", "", "媒体库内 .strm 相对路径（index 必填）")
	title := fs.String("title", "", "片名（新建条目用）")
	year := fs.Int("year", 0, "年份（新建条目用）")
	rootCID := fs.String("root-cid", "", "115 已整理根目录 cid（backfill-pickcode 用；缺省读 app_setting）")
	limit := fs.Int("limit", 0, "批量处理上限（index-batch：0 = 按 config library.batch_index_limit，-1 = 不限；backfill-pickcode：0/-1 = 不限；baseline-scan/degrade-drill：0/-1 = 已入库全量，>0 = 按上次检测最旧抽样前 N）")
	entry := fs.String("entry", "", "统一入口基地址（degrade-drill 用；缺省用 config server.base_url，否则 http://<server.addr>）")
	threshold := fs.Float64("threshold", 0.99, "可播比例门槛（baseline-scan/degrade-drill，BR-A5/BR-A9 ≥99%）")
	jsonOut := fs.Bool("json", false, "baseline-scan/degrade-drill 以 JSON 输出结果")
	runID := fs.String("run-id", "", "baseline-scan/degrade-drill 固定报告 id（幂等重跑用；缺省按 UTC 时间戳生成）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 批量动作（backfill-pickcode / index-batch / reset-direct / baseline-scan / degrade-drill）不按单条条目走：
	// 前两者要跑很久，且都要能 Ctrl-C 中断；reset-direct 可全量执行。
	batch := *action == "backfill-pickcode" || *action == "index-batch" || *action == "reset-direct" || *action == "baseline-scan" || *action == "degrade-drill"
	if !batch && strings.TrimSpace(*pickcode) == "" {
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
	// 单条动作给 60s 预算；批量动作用可中断上下文（Ctrl-C 优雅收尾并打印已完成统计）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if batch {
		sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx = sigCtx
	} else {
		tctx, tcancel := context.WithTimeout(ctx, 60*time.Second)
		defer tcancel()
		ctx = tctx
	}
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

	// 批量动作：不按 pickcode 定位单条条目，提前分流。
	switch *action {
	case "backfill-pickcode":
		return runBackfillPickcode(ctx, cfg, st, svc, cred, *rootCID, *limit)
	case "index-batch":
		return runIndexBatch(ctx, cfg, st, svc, *limit)
	case "reset-direct":
		return runResetDirect(ctx, svc, strings.TrimSpace(*pickcode))
	case "baseline-scan":
		return runBaselineScan(ctx, cfg, st, *limit, *threshold, *runID, *jsonOut)
	case "degrade-drill":
		return runDegradeDrill(ctx, cfg, st, *limit, *entry, *threshold, *runID, *jsonOut)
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
		// BR-5.8 方案 A：入库后让 Emby 提前探一次（降级/失效条目不预热）。
		if m2, gerr := st.GetMediaItem(ctx, item.ID); gerr == nil && m2.State == library.StateIndexed {
			triggerEmbyPrewarm(ctx, cfg, []store.MediaItem{m2})
		}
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
		if m2, gerr := st.GetMediaItem(ctx, item.ID); gerr == nil && m2.State == library.StateIndexed {
			triggerEmbyPrewarm(ctx, cfg, []store.MediaItem{m2})
		}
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

// runResetDirect 批量把 mode=direct 的老条目重置回 redirect（BR-5 待办 #8）。
// --pickcode 可单条过滤；省略则处理全部 direct 条目。只写本地（.strm + strm_link），不调 115。
func runResetDirect(ctx context.Context, svc *library.Service, pickcode string) error {
	res, err := svc.ResetDirectToRedirect(ctx, pickcode)
	if err != nil {
		return fmt.Errorf("reset-direct: %w", err)
	}
	for _, it := range res.Items {
		fmt.Printf("重置为 redirect: item=%d pickcode=%s written=%v url_changed=%v\n",
			it.MediaItemID, it.Pickcode, it.Written, it.LinkChanged)
	}
	for _, f := range res.Failures {
		fmt.Fprintf(os.Stderr, "重置失败: %s\n", f)
	}
	fmt.Printf("reset-direct 统计: candidates=%d reset=%d written=%d unchanged=%d failed=%d\n",
		res.Candidates, res.Reset, res.Written, res.Unchanged, res.Failed)
	if res.Candidates == 0 {
		fmt.Println("没有 direct 模式条目")
	}
	if res.Failed > 0 {
		return fmt.Errorf("reset-direct: %d 条失败", res.Failed)
	}
	return nil
}

// ===== BR-5 W-13：入库自动化与存量补录 =====

// runBackfillPickcode 批量回填条目的 115 pickcode（W-13 存量补录第一步）。
//
// 115 列目录必须单并发 + 最小间隔 + 抖动 + 失败退避（BR-R1），且可 Ctrl-C 中断。
// 回填只写 media_item.p115_pickcode，不碰 .strm、不取直链。
func runBackfillPickcode(ctx context.Context, cfg config.Config, st *store.Store, svc *library.Service, cred *transfer.CredStore, rootCID string, limit int) error {
	cookie, err := p115Cookie(ctx, cred, cfg)
	if err != nil {
		return err
	}
	cid, err := resolveLibraryRootCID(ctx, st, rootCID)
	if err != nil {
		return err
	}
	if limit < 0 {
		limit = 0 // -1 = 不限
	}
	minGap := time.Duration(cfg.Transfer.MinReadGapMS) * time.Millisecond
	if minGap <= 0 {
		minGap = time.Second
	}
	limiter := ratelimit.New(ratelimit.Config{
		MinGap:      minGap,
		Jitter:      0.5,
		BackoffBase: 30 * time.Second,
		BackoffMax:  10 * time.Minute,
	})
	lister := p115PickcodeLister{p115: netdisk.NewP115(), limiter: limiter}
	fmt.Printf("回填 pickcode：已整理根目录 cid=%s，列目录限速 %dms±50%%（失败退避 30s 起、上限 10min；Ctrl-C 可中断）\n",
		cid, minGap.Milliseconds())
	res, err := svc.BackfillPickcodes(ctx, lister, cookie, cid, limit)
	// 统计先打：Ctrl-C 中断时也要看到已完成部分的数字。
	fmt.Printf("回填统计: scanned=%d matched=%d updated=%d skipped=%d failed=%d\n",
		res.Scanned, res.Matched, res.Updated, res.Skipped, res.Failed)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "已中断（Ctrl-C）：以上为中断前已完成的统计；回填幂等，可重跑续做")
			return nil
		}
		return fmt.Errorf("回填 pickcode: %w", err)
	}
	return nil
}

// runIndexBatch 批量把「已刮削 + 有 pickcode」的条目入库（W-13 存量补录第二步）。
//
// 逐条调 library.Index（幂等：重复跑不重写、不产生重复行）。
// 没有 pickcode 的条目在查询层就排除了——否则 Index 会退化成取 115 直链（UA 绑定、会过期、
// 还要续期），批量下会打出上百次取链。本地写盘为主（redirect 模式不调 115），
// 仍按 library.batch_min_gap_ms 限速；结束时合并触发一次 Emby 扫库。
func runIndexBatch(ctx context.Context, cfg config.Config, st *store.Store, svc *library.Service, limit int) error {
	n := limit
	if n == 0 {
		n = cfg.Library.BatchIndexLimit
	}
	if n < 0 {
		n = 0 // -1 = 不限
	}
	items, err := st.ListItemsReadyToIndex(ctx, n)
	if err != nil {
		return err
	}
	total, err := st.CountItemsReadyToIndex(ctx)
	if err != nil {
		return err
	}
	missingPC, err := st.CountScrapedItemsMissingPickcode(ctx)
	if err != nil {
		return err
	}
	missingPath, err := st.CountScrapedItemsMissingStrmPath(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("批量入库候选 %d 条，本次处理 %d 条\n", total, len(items))
	if missingPC > 0 {
		fmt.Printf("跳过 %d 条（已刮削但没有 pickcode）——先跑 --action backfill-pickcode 补录 pickcode\n", missingPC)
	}
	if missingPath > 0 {
		fmt.Printf("跳过 %d 条（没有 .strm 相对路径，整理未落路径）\n", missingPath)
	}
	if total > len(items) {
		fmt.Printf("剩余 %d 条待下次（提高 --limit 或重复执行；入库幂等）\n", total-len(items))
	}
	if len(items) == 0 {
		fmt.Println("没有可入库的条目")
		return nil
	}
	gap := time.Duration(cfg.Library.BatchMinGapMS) * time.Millisecond
	if gap <= 0 {
		gap = time.Second
	}
	var ok, failed int
	var indexed []store.MediaItem
	interrupted := false
	for i, m := range items {
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		res, ierr := svc.Index(ctx, m.ID, 0)
		if ierr != nil {
			failed++
			fmt.Printf("入库失败 item=%d: %v\n", m.ID, ierr)
		} else {
			ok++
			m.State = library.StateIndexed
			indexed = append(indexed, m)
			fmt.Printf("入库完成 item=%d state=%s written=%v\n", m.ID, res.State, res.Written)
		}
		if i < len(items)-1 {
			if werr := sleepWithJitter(ctx, gap); werr != nil {
				interrupted = true
				break
			}
		}
	}
	if interrupted {
		fmt.Printf("已中断（Ctrl-C）：成功 %d 条，失败 %d 条（入库幂等，可重跑续做）\n", ok, failed)
	}
	fmt.Printf("批量入库汇总: 成功=%d 跳过=%d 失败=%d\n", ok, missingPC+missingPath, failed)
	// 合并触发一次 Emby 扫库（逐条刷库成本太高）。
	triggerEmbyRefreshBatch(ctx, cfg)
	// 再逐条预热探测（BR-5.8 方案 A）：已入库条目首次探测 ~3.4s，串行限速。
	if len(indexed) > 0 && !interrupted {
		triggerEmbyPrewarm(ctx, cfg, indexed)
	}
	return nil
}

// p115PickcodeLister 把 netdisk.P115 适配成 library.PickcodeLister（BR-5 W-13 批量补录）。
// 列目录请求一律过 ratelimit 节流器：单并发 + 最小间隔 + 抖动 + 失败退避（BR-R1）。
type p115PickcodeLister struct {
	p115    *netdisk.P115
	limiter *ratelimit.Limiter
}

// ListDir 列出 115 指定目录（cid 为空视为根目录 0），返回条目名与 pickcode。
func (l p115PickcodeLister) ListDir(ctx context.Context, cookie, cid string) ([]library.PickcodeEntry, error) {
	var out []library.PickcodeEntry
	err := l.limiter.Do(ctx, func() error {
		entries, err := l.p115.ListDir(ctx, cookie, cid)
		if err != nil {
			return err
		}
		out = make([]library.PickcodeEntry, 0, len(entries))
		for _, e := range entries {
			out = append(out, library.PickcodeEntry{
				ID: e.ID, Name: e.Name, PickCode: e.PickCode, IsDir: e.IsDir,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// resolveLibraryRootCID 解析 115 已整理根目录（媒体库根）cid：
// --root-cid 显式指定优先；否则读 app_setting（/netdisk 页面选择的「已整理」目录）。
func resolveLibraryRootCID(ctx context.Context, st *store.Store, flagCID string) (string, error) {
	if cid := strings.TrimSpace(flagCID); cid != "" {
		return cid, nil
	}
	raw, err := st.GetSetting(ctx, "netdisk.p115.dir.library")
	if err != nil {
		return "", errors.New("未配置 115 已整理根目录 cid（--root-cid 指定，或在 /netdisk 页面选择「已整理」目录）")
	}
	var e struct {
		CID string `json:"cid"`
	}
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return "", fmt.Errorf("app_setting netdisk.p115.dir.library 解析失败: %w", err)
	}
	if cid := strings.TrimSpace(e.CID); cid != "" {
		return cid, nil
	}
	return "", errors.New("未配置 115 已整理根目录 cid（--root-cid 指定，或在 /netdisk 页面选择「已整理」目录）")
}

// p115Cookie 取 115 cookie：凭据库优先（扫码绑定后加密落 credential 表），config 明文兜底。
func p115Cookie(ctx context.Context, cred *transfer.CredStore, cfg config.Config) (string, error) {
	if cred != nil {
		if c, err := cred.GetCookie(ctx, "p115"); err == nil && strings.TrimSpace(c) != "" {
			return c, nil
		}
	}
	if c := strings.TrimSpace(cfg.Netdisk.P115Cookie); c != "" {
		return c, nil
	}
	return "", errors.New("未绑定 115 凭据（扫码绑定，或在 config.yaml 配 netdisk.p115_cookie）")
}

// sleepWithJitter 按最小间隔 + 抖动等待（BR-R1：批量入库之间要留间隔）。
func sleepWithJitter(ctx context.Context, gap time.Duration) error {
	if gap <= 0 {
		return ctx.Err()
	}
	d := gap + time.Duration(rand.Int63n(int64(gap/2)+1))
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// triggerEmbyRefreshBatch 在批量入库结束时合并触发一次 Emby 扫库（逐条刷库成本太高）。
// 失败只记降级提示：.strm 已落盘，Emby 侧晚点可见，条目状态不受影响。
func triggerEmbyRefreshBatch(ctx context.Context, cfg config.Config) {
	if !cfg.Emby.LibraryRefresh {
		return
	}
	if strings.TrimSpace(cfg.Emby.BaseURL) == "" {
		fmt.Fprintln(os.Stderr, "emby 刷新跳过: 未配置 emby.base_url")
		return
	}
	// 独立的超时上下文：入库可能已耗尽主上下文的预算，刷新是旁路动作，不该因预算用尽而白跑。
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer rcancel()
	if err := embyclient.New(cfg.Emby.BaseURL, cfg.Emby.APIKey).Refresh(rctx); err != nil {
		fmt.Fprintf(os.Stderr, "emby 刷新失败（降级，不改条目状态）: %v\n", err)
		return
	}
	fmt.Println("emby 刷新已触发（批量入库合并触发一次）")
}
