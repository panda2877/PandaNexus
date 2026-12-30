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

// runGateway 启动入口层常驻播放网关。
// 与中枢（serve）分成两个独立进程：中枢挂掉时，网关仍能完成 Emby 反代、
// 拉流拦截 302 与 115 换链，已入库内容照常可播（BR-R4 / BR-A9）。
func runGateway(args []string) error {
	fs := flag.NewFlagSet("gateway", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	addr := fs.String("addr", "", "监听地址（默认 gateway.addr，否则 server.addr）")
	hub := fs.String("hub", "", "中枢内部地址（默认 gateway.hub，否则 http://127.0.0.1:8081）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("gateway: 打开数据库: %w", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("gateway: 迁移数据库: %w", err)
	}

	hubURL := *hub
	if hubURL == "" {
		hubURL = cfg.Gateway.Hub
	}
	if hubURL == "" {
		hubURL = "http://127.0.0.1:8081"
	}
	g, err := server.NewGateway(cfg, st, version, hubURL)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	listen := *addr
	if listen == "" {
		listen = cfg.Gateway.Addr
	}
	if listen == "" {
		listen = cfg.Server.Addr
	}
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	log.Printf("pandanexus gateway %s 启动：监听 %s，中枢 %s", version, listen, hubURL)
	return g.Run(ctx, listen)
}
