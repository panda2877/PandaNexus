package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/playbackdrill"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

// runBaselineScan 是 BR-5 §12 的基线扫描动作（library --action baseline-scan）。
// 只读探测已入库条目的 .strm 链路有效性，按 BR-11 口径落 report 一条记录。
func runBaselineScan(ctx context.Context, cfg config.Config, st *store.Store, limit int, threshold float64, runID string, jsonOut bool) error {
	svc := newPlaybackDrill(cfg, st, "", threshold)
	rep, err := svc.BaselineScan(ctx, playbackdrill.Options{Limit: limit, Threshold: threshold, RunID: runID})
	if err != nil {
		return err
	}
	return printEvidence(rep, jsonOut)
}

// runDegradeDrill 是 BR-5 §12 的降级演练统计动作（library --action degrade-drill）。
// 前提：操作者已手工停掉中枢业务进程（保留入口网关 + Emby）。本命令不会停/启任何服务，
// 只经统一入口 /emby 路径发起播放探测并把比例统计与归因落 report。
func runDegradeDrill(ctx context.Context, cfg config.Config, st *store.Store, limit int, entry string, threshold float64, runID string, jsonOut bool) error {
	entryBase := strings.TrimSpace(entry)
	if entryBase == "" {
		entryBase = cfg.Server.EntryBaseURL()
	}
	if !jsonOut {
		fmt.Fprintln(os.Stderr, "降级演练前提：请先手工停掉中枢业务进程（systemctl stop pandanexus），保留入口网关 + Emby；本工具不会停/启任何服务。")
	}
	svc := newPlaybackDrill(cfg, st, entryBase, threshold)
	rep, err := svc.DegradeDrill(ctx, playbackdrill.Options{Limit: limit, Threshold: threshold, RunID: runID})
	if err != nil {
		return err
	}
	return printEvidence(rep, jsonOut)
}

func newPlaybackDrill(cfg config.Config, st *store.Store, entryBase string, threshold float64) *playbackdrill.Service {
	rawRet, sumRet, maxBytes := cfg.Report.RetentionDurations()
	rep := report.NewService(st, report.Config{Dir: cfg.Data.Dir, RawRetention: rawRet, SumRetention: sumRet, MaxBytes: maxBytes})
	return playbackdrill.New(st, rep, playbackdrill.Config{
		Root:           cfg.Media.Root,
		DefaultUA:      cfg.Playback.DefaultUA,
		EntryBaseURL:   entryBase,
		EmbyAPIKey:     cfg.Emby.APIKey,
		EmbyMediaMount: cfg.Emby.MediaMount,
		Limiter:        playbackdrill.NewLimiter(cfg.Patrol),
		Now:            time.Now,
		Threshold:      threshold,
	})
}

func printEvidence(rep playbackdrill.EvidenceReport, jsonOut bool) error {
	if jsonOut {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	r := rep.Ratio
	fmt.Printf("模式=%s 报告 id=%s 耗时=%dms\n", rep.Mode, rep.ReportID, rep.ElapsedMS)
	if rep.SkippedExisting {
		fmt.Println("幂等：该报告 id 已存在，未重复落库")
	}
	fmt.Printf("已入库总数=%d 抽样探测=%d 成功=%d 失败=%d\n", r.IndexedTotal, r.Sampled, r.Success, r.Failed)
	fmt.Printf("可播比例(成功/已入库)=%.4f%% 样本内比例=%.4f%% 门槛=%.2f%% 达标=%v\n",
		r.SuccessRatio*100, r.SampleRatio*100, r.Threshold*100, r.Passed)
	if r.SampledOnly {
		fmt.Println("注意：本次为抽样，可播比例分母仍是已入库总数（BR-5 §12 保守口径）")
	}
	fmt.Println("归因分类：")
	order := []string{
		playbackdrill.AttrOK,
		playbackdrill.AttrLinkInvalid,
		playbackdrill.AttrResourceDeleted,
		playbackdrill.AttrEntry,
		playbackdrill.AttrEmby,
		playbackdrill.AttrTranscode,
		playbackdrill.AttrUnknown,
	}
	for _, k := range order {
		if n, ok := r.Counts[k]; ok {
			fmt.Printf("  %-17s %d\n", k, n)
		}
	}
	shown := 0
	for _, it := range rep.Items {
		if it.Attribution == playbackdrill.AttrOK {
			continue
		}
		if shown == 0 {
			fmt.Println("失败条目（最多展示 10 条）：")
		}
		fmt.Printf("  %s [%s] %s\n", it.Target, it.Attribution, it.Detail)
		shown++
		if shown >= 10 {
			break
		}
	}
	if rep.Mode == playbackdrill.ModeBaseline {
		missingStrm, missingNFO := 0, 0
		for _, it := range rep.Items {
			if !it.StrmPresent {
				missingStrm++
			}
			if !it.NFOPresent {
				missingNFO++
			}
		}
		fmt.Printf("元数据齐全性：.strm 缺失=%d .nfo 缺失=%d\n", missingStrm, missingNFO)
	}
	if !r.Passed {
		return errors.New("比例未达门槛（报告已落库，见 report id=" + rep.ReportID + "）")
	}
	return nil
}
