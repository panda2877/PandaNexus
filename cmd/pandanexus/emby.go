package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
	"pandanexus/internal/store"
)

// runEmby 是 Emby 侧运维动作。
//
//	pandanexus emby --config FILE --action ensure-libraries [--dry-run]
//	pandanexus emby --config FILE --action prewarm [--limit N] [--pickcode PC]
//
// ensure-libraries（BR-5 #7）：只建缺失的库（电影 movies /media/电影、电视剧 tvshows /media/电视剧）；
// 已存在同名+同类型+同路径则跳过，重复执行幂等。
//
// prewarm（BR-5.8 方案 A）：让 Emby 提前对 .strm 做一次媒体探测并缓存进 Emby 库
// （Emby 4.10 不读 nfo 里的 streamdetails，探测是惰性的、首次 ~3.4s，之后 15ms）。
// 默认对全部「已入库」条目做一次性预热；--limit 限制条数；--pickcode 只做指定条目。
func runEmby(args []string) error {
	fs := flag.NewFlagSet("emby", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "ensure-libraries", "ensure-libraries | prewarm")
	dryRun := fs.Bool("dry-run", false, "只检查并打印将要做的事，不建库")
	mount := fs.String("media-mount", "", "覆盖 emby.media_mount（默认读配置，未配则 /media）")
	pickcode := fs.String("pickcode", "", "prewarm：只处理该 pickcode 的条目（可省略 = 全部已入库条目）")
	limit := fs.Int("limit", 0, "prewarm：最多处理多少条（0 = 不限）")
	wait := fs.Duration("wait", 0, "prewarm：等待条目出现在 Emby 库里的最长时间（默认 20s）")
	interval := fs.Duration("interval", 0, "prewarm：等待 Emby 扫库的轮询间隔（默认 1s）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	m := strings.TrimSpace(*mount)
	if m == "" {
		m = cfg.Emby.MediaMount
	}
	switch *action {
	case "ensure-libraries":
		return runEmbyEnsureLibraries(cfg, m, *dryRun)
	case "prewarm":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runEmbyPrewarm(ctx, cfg, *pickcode, *limit, m, *wait, *interval)
	default:
		return fmt.Errorf("emby: 未知 action %q（可用：ensure-libraries、prewarm）", *action)
	}
}

func runEmbyEnsureLibraries(cfg config.Config, mount string, dryRun bool) error {
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	specs := embyclient.DefaultLibrarySpecs(mount)
	client := embyclient.New(base, cfg.Emby.APIKey)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results, err := embyclient.EnsureLibraries(ctx, client, specs, embyclient.EnsureOptions{DryRun: dryRun})
	for _, r := range results {
		line := fmt.Sprintf("%-8s %s (%s) %s", r.Action, r.Name, r.CollectionType, r.Location)
		if r.Action == embyclient.EnsureSkipped {
			line += "  [dry-run，未写入]"
		}
		fmt.Println(line)
	}
	if err != nil {
		return err
	}
	if len(results) == 0 {
		return errors.New("emby: 没有待处理的媒体库定义")
	}
	return nil
}

// runEmbyPrewarm 对「已入库 + 有 .strm 相对路径」的条目逐条触发 Emby 预热探测。
// 串行执行（受限速约束 BR-R1）：首次探测 ~3.4s，已缓存 ~15ms；失败的条目继续下一条，
// 最后汇总 ok/failed。全部失败才返回错误（不因个别失败中断整批）。
func runEmbyPrewarm(ctx context.Context, cfg config.Config, pickcode string, limit int, mount string, wait, interval time.Duration) error {
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		return errors.New("emby: 未配置 emby.base_url，无法预热")
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	var targets []store.PrewarmTarget
	if pc := strings.TrimSpace(pickcode); pc != "" {
		mi, gerr := st.GetMediaItemByPickcode(ctx, pc)
		if gerr != nil {
			return fmt.Errorf("emby: 没有 pickcode=%s 的条目: %w", pc, gerr)
		}
		if mi.State != "已入库" {
			return fmt.Errorf("emby: 条目 pickcode=%s state=%s（只有已入库条目才预热）", pc, mi.State)
		}
		if strings.TrimSpace(mi.StrmRelPath) == "" {
			return fmt.Errorf("emby: 条目 pickcode=%s 缺少 .strm 相对路径", pc)
		}
		targets = []store.PrewarmTarget{{ID: mi.ID, P115Pickcode: mi.P115Pickcode, StrmRelPath: mi.StrmRelPath}}
	} else {
		targets, err = st.ListIndexedItemsForPrewarm(ctx, limit)
		if err != nil {
			return err
		}
	}
	if len(targets) == 0 {
		fmt.Println("emby: 没有可预热的已入库条目")
		return nil
	}
	if wait <= 0 {
		wait = embyclient.PrewarmDefaultWait
	}
	if interval <= 0 {
		interval = embyclient.PrewarmDefaultInterval
	}
	client := embyclient.New(base, cfg.Emby.APIKey)
	opts := embyclient.PrewarmOptions{Wait: wait, Interval: interval}
	fmt.Printf("预热候选 %d 条（wait=%s interval=%s；Ctrl-C 可中断）\n", len(targets), wait, interval)
	var ok, failed int
	for i, t := range targets {
		if ctx.Err() != nil {
			fmt.Printf("已中断：成功=%d 失败=%d（已完成的 Emby 已缓存，可重跑续做）\n", ok, failed)
			return nil
		}
		start := time.Now()
		p := embyclient.ItemPath(mount, t.StrmRelPath)
		perr := client.PrewarmPath(ctx, p, opts)
		if perr != nil {
			failed++
			fmt.Fprintf(os.Stderr, "预热失败 [%d/%d] item=%d pickcode=%s: %v\n", i+1, len(targets), t.ID, t.P115Pickcode, perr)
			continue
		}
		ok++
		fmt.Printf("预热完成 [%d/%d] item=%d pickcode=%s 耗时=%s\n",
			i+1, len(targets), t.ID, t.P115Pickcode, time.Since(start).Round(time.Millisecond))
	}
	fmt.Printf("预热汇总: 成功=%d 失败=%d 共=%d\n", ok, failed, len(targets))
	if ok == 0 && failed > 0 {
		return fmt.Errorf("emby: 预热全部失败（%d 条）", failed)
	}
	return nil
}

// triggerEmbyPrewarm 在入库成功后让 Emby 提前探一次（BR-5.8 方案 A）。
//
// 前置：emby.prewarm && emby.library_refresh && 配了 emby.base_url，否则跳过。
// 旁路动作：失败只打降级提示，不改条目状态、不返回错误。
// 串行逐条执行：首次探测 ~3.4s（经 Emby→302→115 探一次），之后 ~15ms。
func triggerEmbyPrewarm(ctx context.Context, cfg config.Config, items []store.MediaItem) {
	if !cfg.Emby.Prewarm || !cfg.Emby.LibraryRefresh {
		return
	}
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		return
	}
	valid := make([]store.MediaItem, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.StrmRelPath) != "" {
			valid = append(valid, it)
		}
	}
	if len(valid) == 0 {
		return
	}
	budget := 30*time.Second + time.Duration(len(valid))*time.Minute
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	client := embyclient.New(base, cfg.Emby.APIKey)
	for _, it := range valid {
		start := time.Now()
		p := embyclient.ItemPath(cfg.Emby.MediaMount, it.StrmRelPath)
		if err := client.PrewarmPath(pctx, p, embyclient.PrewarmOptions{}); err != nil {
			fmt.Fprintf(os.Stderr, "emby 预热失败（降级，不改条目状态）: item=%d pickcode=%s %v\n", it.ID, it.P115Pickcode, err)
			continue
		}
		fmt.Printf("emby 预热完成: item=%d pickcode=%s 耗时=%s\n", it.ID, it.P115Pickcode, time.Since(start).Round(time.Millisecond))
	}
}
