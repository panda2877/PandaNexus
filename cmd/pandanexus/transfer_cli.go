package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// runTransfer 是 `pandanexus transfer` 子命令：不经过登录态，用真实适配器提交/执行转存任务。
// 主要给真机联调使用（与 web 页面的 /transfers 表单等价）。
func runTransfer(args []string) error {
	fs := flag.NewFlagSet("transfer", flag.ContinueOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "配置文件路径")
	urlStr := fs.String("url", "", "分享链接（含提取码）")
	dir := fs.String("dir", "/待整理", "115 目标目录")
	kind := fs.String("kind", "crosspan", "任务类型 share|crosspan|baidu_crosspan")
	doRun := fs.Bool("run", true, "提交后立即执行一次 worker")
	timeout := fs.Duration("timeout", 30*time.Minute, "超时")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *urlStr == "" {
		return errors.New("transfer: 需要 --url 分享链接")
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
	p115Cli := netdisk.NewP115()
	p115Adapter := transfer.NewP115Adapter(p115Cli, cred)
	quark := transfer.NewQuarkAdapter(cred, cfg.Transfer.QuarkTempDir)
	baidu := transfer.NewBaiduAdapter(cred, cfg.Transfer.BaiduTempDir)
	svc := transfer.NewServiceWithBaidu(st, p115Adapter, quark, baidu, transfer.NewHTTPDownloader(http.DefaultClient), cred, transfer.FromConfig(cfg.Transfer, cfg.Netdisk))

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	task, created, err := svc.Submit(ctx, *urlStr, *dir, *kind)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "提交: id=%d 新建=%v state=%s kind=%s dir=%s\n", task.ID, created, task.State, task.Kind, task.TargetDir)
	if !*doRun {
		return nil
	}
	// 已存在且处于失败终态的任务先手动重试（与页面上的「重试」按钮等价）。
	if !created && task.State != store.TransferDone && task.State != store.TransferSkipped {
		if rerr := svc.Retry(ctx, task.ID); rerr != nil {
			return rerr
		}
	}
	n, rerr := svc.RunOnce(ctx)
	got, gerr := st.GetTransferTask(ctx, task.ID)
	subs, lerr := st.ListTransferSubtasks(ctx, task.ID)
	fmt.Fprintf(os.Stderr, "执行: processed=%d state=%s attempts=%d reason=%q\n", n, got.State, got.Attempts, got.FailureReason)
	if rerr != nil {
		fmt.Fprintf(os.Stderr, "  run_err: %v\n", rerr)
	}
	if gerr != nil {
		fmt.Fprintf(os.Stderr, "  get_err: %v\n", gerr)
	}
	if lerr != nil {
		fmt.Fprintf(os.Stderr, "  list_err: %v\n", lerr)
	}
	for _, s := range subs {
		fmt.Fprintf(os.Stderr, "  - %s state=%s reason=%q progress=%d/%d\n", s.FilePath, s.State, s.Reason, s.UploadedParts, s.TotalParts)
	}
	if got.RawError != "" {
		fmt.Fprintf(os.Stderr, "  raw_error: %s\n", got.RawError)
	}
	if rerr != nil {
		return rerr
	}
	if got.State != store.TransferDone && got.State != store.TransferSkipped {
		return nil
	}
	return nil
}
