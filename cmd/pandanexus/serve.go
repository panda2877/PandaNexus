package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"pandanexus/internal/config"
	"pandanexus/internal/server"
	"pandanexus/internal/store"
)

// runServe 启动中枢 HTTP 服务（SSR + REST API）。
func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	addr := fs.String("addr", "", "覆盖监听地址（默认取 config server.addr）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if err := cfg.EnsureDirs(); err != nil {
		return err
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("serve: 打开数据库: %w", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("serve: 迁移数据库: %w", err)
	}

	srv := server.New(cfg, st, version)
	if err := srv.SeedExposures(ctx); err != nil {
		log.Printf("serve: 写入暴露面清单失败: %v", err)
	}
	listen := cfg.Server.Addr
	if *addr != "" {
		listen = *addr
	}
	log.Printf("pandanexus %s 启动：监听 %s，数据 %s，媒体库 %s", version, listen, cfg.Data.Dir, cfg.Media.Root)
	return srv.Run(ctx, listen)
}
