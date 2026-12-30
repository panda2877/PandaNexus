package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/patrol"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// runPatrol 手动执行一轮低频巡检（BR-5 步骤 5 / B-5.1：到期续期 + 样本抽检 + 结果落库）。
func runPatrol(args []string) error {
	fs := flag.NewFlagSet("patrol", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	jsonOut := fs.Bool("json", false, "以 JSON 输出本轮报告")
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
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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
	rawRet, sumRet, maxBytes := cfg.Report.RetentionDurations()
	rep := report.NewService(st, report.Config{Dir: cfg.Data.Dir, RawRetention: rawRet, SumRetention: sumRet, MaxBytes: maxBytes})
	pt := patrol.New(st, svc, rep, patrol.FromConfig(cfg.Patrol, cfg.Playback.DefaultUA))
	round, err := pt.RunOnce(ctx)
	if err != nil {
		return err
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(round, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	status := "ok"
	if !round.OK {
		status = "failed"
	}
	fmt.Printf("巡检轮次 %s：%s，条目 %d，耗时 %dms\n", round.ID, status, len(round.Items), round.ElapsedMS)
	for _, it := range round.Items {
		fmt.Printf("  [%s] %s %s (%dms) %s\n", it.Result, it.Kind, it.Target, it.ElapsedMS, it.Detail)
	}
	return nil
}
