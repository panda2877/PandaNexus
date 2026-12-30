package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
)

// runEmby 是 Emby 侧运维动作（BR-5 #7 媒体库幂等 ensure）。
//
//	pandanexus emby --config FILE --action ensure-libraries [--dry-run]
//
// 只建缺失的库（电影 movies /media/电影、电视剧 tvshows /media/电视剧）；
// 已存在同名+同类型+同路径则跳过，重复执行幂等。
func runEmby(args []string) error {
	fs := flag.NewFlagSet("emby", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "ensure-libraries", "ensure-libraries")
	dryRun := fs.Bool("dry-run", false, "只检查并打印将要做的事，不建库")
	mount := fs.String("media-mount", "", "覆盖 emby.media_mount（默认读配置，未配则 /media）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *action != "ensure-libraries" {
		return fmt.Errorf("emby: 未知 action %q（可用：ensure-libraries）", *action)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	m := strings.TrimSpace(*mount)
	if m == "" {
		m = cfg.Emby.MediaMount
	}
	specs := embyclient.DefaultLibrarySpecs(m)
	client := embyclient.New(base, cfg.Emby.APIKey)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results, err := embyclient.EnsureLibraries(ctx, client, specs, embyclient.EnsureOptions{DryRun: *dryRun})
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
