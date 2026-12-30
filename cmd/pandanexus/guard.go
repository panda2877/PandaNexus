package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/guard"
	"pandanexus/internal/health"
	"pandanexus/internal/httpclient"
	"pandanexus/internal/store"
)

// runGuard 子命令：BR-8 不变量守护的运维动作。
//
//	guard init   一次性初始化写入：把破坏 INV-1/INV-2 的开关改回安全值并留审计
//	guard check  立即跑一轮不变量校验（只读）
//
// guard init 默认是演练（只打印将要改什么），加 --apply 才真正写入。
func runGuard(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法：pandanexus guard <init|check> [选项]")
	}
	switch args[0] {
	case "init":
		return runGuardInit(args[1:])
	case "check":
		return runGuardCheck(args[1:])
	default:
		return fmt.Errorf("未知子命令 %q（可用：init / check）", args[0])
	}
}

// storeAudit 把一次性写入落到 emby_sync_audit（BR-8.6）。
type storeAudit struct{ st *store.Store }

func (a storeAudit) Write(ctx context.Context, operator, switchName, oldVal, newVal, reason string) error {
	return a.st.InsertEmbySyncAudit(ctx, store.EmbySyncAudit{
		Operator: operator, SwitchName: switchName,
		OldValue: oldVal, NewValue: newVal, Reason: reason,
	})
}

func runGuardInit(args []string) error {
	fs := flag.NewFlagSet("guard init", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	apply := fs.Bool("apply", false, "真正写入（默认只演练并打印将要改的开关）")
	withTranscode := fs.Bool("with-transcode", false, "同时关闭 INV-2 的转码类开关（影响播放能力，默认不动）")
	operator := fs.String("operator", "ops", "审计记录里的操作者")
	reason := fs.String("reason", "BR-8 不变量初始化写入", "审计记录里的原因")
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return err
	}

	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	insp := guard.NewEmbyInspector(base, cfg.Emby.APIKey, 20*time.Second)
	fixes, err := guard.PlanFixes(ctx, insp, *withTranscode)
	if err != nil {
		return err
	}
	if len(fixes) == 0 {
		fmt.Println("不需要修改：不变量相关开关都已处于安全值")
		return nil
	}
	fmt.Printf("将修改 %d 个开关：\n", len(fixes))
	for _, f := range fixes {
		fmt.Println("  -", f.String())
	}
	if !*apply {
		fmt.Println("\n（演练模式，未写入；确认无误后加 --apply 执行）")
		return nil
	}

	// 审计：每次写入落 emby_sync_audit（谁、何时、把哪个开关从什么改成什么、为什么）。
	audit := guard.AuditSink(storeAudit{st: st})
	n, err := guard.ApplyFixes(ctx, insp, fixes, *operator, *reason, audit)
	if err != nil {
		return fmt.Errorf("写入失败（已改 %d 项）：%w", n, err)
	}
	fmt.Printf("\n已写入 %d 个开关，审计记录见 emby_sync_audit\n", n)
	return nil
}

func runGuardCheck(args []string) error {
	fs := flag.NewFlagSet("guard check", flag.ExitOnError)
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	insp := guard.NewEmbyInspector(base, cfg.Emby.APIKey, 20*time.Second)
	// INV-3：与中枢一致，经代理探测（否则会把「没配代理」误判成破坏）。
	if pc, perr := httpclient.New(cfg.Proxy.URL, 15*time.Second); perr == nil {
		insp.ProxyClient = pc
	}
	insp.ProxyProbeKey = cfg.TMDB.APIKey
	if b := strings.TrimRight(strings.TrimSpace(cfg.TMDB.BaseURL), "/"); b != "" {
		insp.ProxyProbeURL = b + "/configuration"
	}
	entry := "http://127.0.0.1:8080/emby"
	// 告警状态与中枢保持一致（CLI 校验也会落 invariant_state / 关闭已恢复的告警）。
	svc := guard.NewService(st, insp, health.NewManager(st, nil), entry, base)
	rep, err := svc.Check(ctx)
	if err != nil {
		return err
	}
	for _, inv := range []string{guard.INV1, guard.INV2, guard.INV3, guard.INV4} {
		fmt.Printf("%-6s %s\n", inv, rep.Verdicts[inv])
	}
	for _, c := range rep.Checks {
		if c.Verdict == guard.VerdictViolated {
			fmt.Printf("  破坏：%s @ %s = %s（%s）\n", c.API, c.FieldPath, c.Value, c.Detail)
		}
	}
	return nil
}
