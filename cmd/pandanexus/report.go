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
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

// runReport 是 BR-11 报告回看/导出 CLI：
//
//	pandanexus report --config FILE --action day    --day YYYYMMDD [--service S] [--json]
//	pandanexus report --config FILE --action list   [--limit N] [--json]
//	pandanexus report --config FILE --action export --from YYYYMMDD --to YYYYMMDD [--format json|md] [--service S] [--out FILE]
//
// 导出与 /reports/export、/api/v1/reports/export 共用 report.Service.Export（同一导出函数）。
func runReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "list", "day|list|export")
	day := fs.String("day", "", "回看日期 YYYYMMDD（UTC）")
	from := fs.String("from", "", "导出起始日 YYYYMMDD")
	to := fs.String("to", "", "导出截止日 YYYYMMDD")
	service := fs.String("service", "", "按服务（探测目标名）过滤")
	format := fs.String("format", "json", "导出格式 json|md")
	limit := fs.Int("limit", 30, "list 返回的最近报告条数")
	outPath := fs.String("out", "", "导出写入文件路径（空 = 输出到标准输出）")
	jsonOut := fs.Bool("json", false, "day 以 JSON 输出")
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
	rawRet, sumRet, maxBytes := cfg.Report.RetentionDurations()
	rep := report.NewService(st, report.Config{Dir: cfg.Data.Dir, RawRetention: rawRet, SumRetention: sumRet, MaxBytes: maxBytes})

	switch strings.ToLower(strings.TrimSpace(*action)) {
	case "day":
		d := strings.TrimSpace(*day)
		if d == "" {
			return errors.New("report day: --day 必填（YYYYMMDD）")
		}
		lines, err := rep.ReadDay(d, *service)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if lines == nil {
			lines = []report.RawLine{}
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{
				"day": d, "service": *service, "items": lines,
			}, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		if len(lines) == 0 {
			fmt.Printf("日期 %s 无记录（service=%q）\n", d, *service)
			return nil
		}
		for _, l := range lines {
			fmt.Printf("[%s] %s %s %s (%dms) %s", l.TS, l.RoundID, l.Target, l.Result, l.ElapsedMS, l.Detail)
			if l.Raw != "" {
				fmt.Printf(" | raw=%s", l.Raw)
			}
			fmt.Println()
		}
		return nil
	case "list":
		reps, err := st.ListReports(ctx, *limit)
		if err != nil {
			return err
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(reps, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		if len(reps) == 0 {
			fmt.Println("暂无报告。")
			return nil
		}
		for _, r := range reps {
			status := "ok"
			if !r.OK {
				status = "failed"
			}
			fmt.Printf("%s  %s  %s  %dms  %s\n", r.ID, r.StartedAt, status, r.ElapsedMS, r.SummaryJSON)
		}
		return nil
	case "export":
		f, t := strings.TrimSpace(*from), strings.TrimSpace(*to)
		if f == "" || t == "" {
			return errors.New("report export: --from/--to 必填（YYYYMMDD）")
		}
		b, err := rep.Export(f, t, *format, *service)
		if err != nil {
			return err
		}
		if *outPath != "" {
			if err := os.WriteFile(*outPath, b, 0o644); err != nil {
				return err
			}
			fmt.Printf("已导出 %d 字节到 %s\n", len(b), *outPath)
			return nil
		}
		_, err = os.Stdout.Write(b)
		return err
	default:
		return fmt.Errorf("report: 未知 --action %q（day|list|export）", *action)
	}
}
