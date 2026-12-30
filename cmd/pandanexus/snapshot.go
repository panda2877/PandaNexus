// snapshot.go pandanexus snapshot 子命令（BR-11.4 配置快照导出与差异对比）。
// 风格对齐 library / patrol：--config 读配置，--db 可覆盖库路径。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/proxy"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

func runSnapshot(args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	dbPath := fs.String("db", "", "SQLite 文件路径（缺省用 config 的 data.dir/pandanexus.db）")
	action := fs.String("action", "list", "save | list | show | diff | export")
	id := fs.Int64("id", 0, "快照 id（show/export 用）")
	a := fs.Int64("a", 0, "基准快照 id（diff 用）")
	b := fs.Int64("b", 0, "对比快照 id（diff 用）")
	limit := fs.Int("limit", 20, "list 返回条数上限")
	out := fs.String("out", "", "export 输出文件路径（缺省 stdout）")
	jsonOut := fs.Bool("json", false, "以 JSON 输出（save/diff）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	path := strings.TrimSpace(*dbPath)
	if path == "" {
		path = cfg.DBPath()
	}
	st, err := store.Open(path)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	rawRet, sumRet, maxBytes := cfg.Report.RetentionDurations()
	svc := report.NewService(st, report.Config{Dir: cfg.Data.Dir, RawRetention: rawRet, SumRetention: sumRet, MaxBytes: maxBytes})

	switch *action {
	case "save":
		snap, err := collectCLISnapshot(ctx, cfg, st)
		if err != nil {
			return err
		}
		sid, sha, err := svc.SaveSnapshot(ctx, snap)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"id": sid, "sha": sha})
		}
		fmt.Printf("snapshot saved: id=%d sha=%s\n", sid, sha)
		return nil
	case "list":
		rows, err := st.LatestConfigSnapshots(ctx, *limit)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Println("（暂无快照）")
			return nil
		}
		for _, c := range rows {
			fmt.Printf("%d\t%s\t%s\n", c.ID, shortSHA(c.SHA), c.CreatedAt)
		}
		return nil
	case "show":
		if *id <= 0 {
			return errors.New("snapshot: show 需要 --id")
		}
		c, err := st.GetConfigSnapshot(ctx, *id)
		if err != nil {
			return err
		}
		fmt.Println(c.ContentJSON)
		return nil
	case "export":
		if *id <= 0 {
			return errors.New("snapshot: export 需要 --id")
		}
		c, err := st.GetConfigSnapshot(ctx, *id)
		if err != nil {
			return err
		}
		if *out == "" {
			fmt.Println(c.ContentJSON)
			return nil
		}
		if err := os.WriteFile(*out, []byte(c.ContentJSON+"\n"), 0o644); err != nil {
			return err
		}
		fmt.Println("exported:", *out)
		return nil
	case "diff":
		if *a <= 0 || *b <= 0 {
			return errors.New("snapshot: diff 需要 --a 与 --b")
		}
		ca, err := st.GetConfigSnapshot(ctx, *a)
		if err != nil {
			return err
		}
		cb, err := st.GetConfigSnapshot(ctx, *b)
		if err != nil {
			return err
		}
		diffs, err := report.DiffSnapshots(ca.ContentJSON, cb.ContentJSON)
		if err != nil {
			return err
		}
		if diffs == nil {
			diffs = []string{}
		}
		if *jsonOut {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"a": *a, "b": *b, "sha_a": ca.SHA, "sha_b": cb.SHA,
				"equal": len(diffs) == 0, "diff": diffs,
			})
		}
		if len(diffs) == 0 {
			fmt.Println("无差异")
			return nil
		}
		for _, d := range diffs {
			fmt.Println(d)
		}
		return nil
	default:
		return fmt.Errorf("snapshot: 未知 action %q（save|list|show|diff|export）", *action)
	}
}

// collectCLISnapshot 采集真实快照；代理只取脱敏计数摘要（控制口不可达时留占位说明）。
func collectCLISnapshot(ctx context.Context, cfg config.Config, st *store.Store) (report.Snapshot, error) {
	summary := ""
	if ctrl := strings.TrimSpace(cfg.Proxy.Controller); ctrl != "" {
		c := proxy.NewClient(ctrl, strings.TrimSpace(cfg.Proxy.ControllerSecret), 2*time.Second)
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		groups, nodes, rules, err := proxy.Summarize(cctx, c)
		cancel()
		if err == nil {
			summary = fmt.Sprintf("节点数=%d 策略组数=%d 规则数=%d", nodes, groups, rules)
		} else {
			summary = "节点数/策略组数/规则数不可用（控制口不可达或未配置）"
		}
	}
	return report.CollectSnapshot(ctx, report.SnapshotOptions{
		Config:       cfg,
		Store:        st,
		ProxySummary: summary,
	}), nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
