package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/health"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// astrBotSecretName 是 AstrBot Open API Key 在凭据库里的凭据名（与中枢一致）。
const astrBotSecretName = "astrbot_api_key"

// runNotify 子命令：通知通道运维。
//
//	notify test          通过已配置通道发一条测试消息（验证能否真的到聊天窗口）
//	notify bots          列出 AstrBot 当前连接的 IM 平台 id
//	notify set-key      从 stdin 读入 Open API Key 并写入凭据库（不回显）
func runNotify(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法：pandanexus notify <test|bots|set-key> [选项]")
	}
	switch args[0] {
	case "test":
		return runNotifyTest(args[1:])
	case "bots":
		return runNotifyBots(args[1:])
	case "set-key":
		return runNotifySetKey(args[1:])
	default:
		return fmt.Errorf("未知子命令 %q（可用：test / bots / set-key）", args[0])
	}
}

// notifyEnv 装好配置、库与凭据，返回 astrbot 通道（可能为 nil）。
func notifyEnv(cfgPath string) (*config.Config, *store.Store, *health.AstrBotNotifier, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, nil, err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, nil, nil, err
	}
	key := strings.TrimSpace(cfg.Notifier.AstrBot.APIKey)
	kr, kerr := transfer.LoadOrCreateKeyring(filepath.Join(cfg.Data.Dir, "keyring"))
	if kerr == nil {
		cred := transfer.NewCredStore(kr, st)
		if key == "" {
			if k, cerr := cred.GetSecret(context.Background(), astrBotSecretName); cerr == nil {
				key = strings.TrimSpace(k)
			}
		}
	}
	n := health.NewAstrBotNotifier(health.AstrBotConfig{
		BaseURL: cfg.Notifier.AstrBot.BaseURL,
		APIKey:  key,
		UMO:     cfg.Notifier.AstrBot.UMO,
		Timeout: time.Duration(cfg.Notifier.AstrBot.TimeoutSec) * time.Second,
	})
	return &cfg, st, n, nil
}

func runNotifyTest(args []string) error {
	fs := flag.NewFlagSet("notify test", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, st, n, err := notifyEnv(*cfgPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if !n.Ready() {
		return fmt.Errorf("astrbot 通道未就绪：缺少 api_key（notify set-key）或 umo（notifier.astrbot.umo）")
	}
	msg := health.Message{
		Level:  health.LevelInfo,
		Title:  "PandaNexus 测试消息",
		Detail: "这是一条来自中枢的通知通道测试消息。收到即说明链路通了。",
	}
	if err := n.Send(context.Background(), msg); err != nil {
		return err
	}
	fmt.Printf("测试消息已投递：umo=%s base=%s\n", n.UMO(), n.BaseURL())
	return nil
}

func runNotifyBots(args []string) error {
	fs := flag.NewFlagSet("notify bots", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, st, n, err := notifyEnv(*cfgPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if strings.TrimSpace(n.APIKey()) == "" {
		return fmt.Errorf("缺少 Open API Key（notify set-key 或配 notifier.astrbot.api_key）")
	}
	bots, err := n.Bots(context.Background())
	if err != nil {
		return err
	}
	fmt.Println("AstrBot 已连接的 IM 平台 id：")
	for _, b := range bots {
		fmt.Println("  -", b)
	}
	fmt.Println("提示：给 bot 发一句话后，可从 AstrBot 会话列表里取该会话的 umo（<平台>:<会话ID>）填到 notifier.astrbot.umo")
	return nil
}

func runNotifySetKey(args []string) error {
	fs := flag.NewFlagSet("notify set-key", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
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
	fmt.Print("粘贴 AstrBot Open API Key（不回显）：")
	var key string
	if _, err := fmt.Scanln(&key); err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("key 为空")
	}
	if err := cred.SetSecret(context.Background(), astrBotSecretName, key); err != nil {
		return err
	}
	fmt.Println("已写入凭据库（credential 表，AES-GCM 加密）。重启中枢后生效。")
	return nil
}
