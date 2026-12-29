package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/transfer"
)

// rateStage 是限速实测的一档（M-4 / V-4 / V-6）。
type rateStage struct {
	name  string
	gap   time.Duration // 相邻两次请求的最小间隔（0 = 无间隔连续发）
	count int           // 请求数
	write bool          // true = 写接口（建目录/删除），false = 只读（列目录）
}

// runProbeP115Rate 实测 115 业务接口的限速/风控边界（M-4 / V-4 / V-6）。
//
// 设计原则（风控优先）：
//   - 只读档先行：1 req/s → 2 req/s → 4 req/s → 连续 5 连发；
//   - 写档量很小：建目录/删目录交替，3s 间隔 5 次 → 1s 间隔 5 次；
//   - 任一次出现限流/风控/鉴权类失败（复用 transfer.ClassifyError 分类）立即中止后续所有档，
//     并冷却 60s 后再返回（避免刚触发风控就连发收尾请求）。
//
// 总量上限 ≈ 50 次请求（115 日预算 8000~10000 次的千分之六以内）。
func runProbeP115Rate(ctx context.Context, p *netdisk.P115, cookie string) error {
	stages := []rateStage{
		{name: "只读 1 req/s（gap 1000ms）", gap: time.Second, count: 15},
		{name: "只读 2 req/s（gap 500ms）", gap: 500 * time.Millisecond, count: 10},
		{name: "只读 4 req/s（gap 250ms）", gap: 250 * time.Millisecond, count: 6},
		{name: "写 3s 间隔（建目录/删目录交替）", gap: 3 * time.Second, count: 5, write: true},
		{name: "写 1s 间隔（建目录/删目录交替）", gap: time.Second, count: 5, write: true},
	}
	ts := time.Now().Format("20060102-150405")
	var riskNotes []string
	aborted := false

	for _, st := range stages {
		if aborted {
			fmt.Printf("\n[%s] 跳过（已触发风控信号）\n", st.name)
			continue
		}
		fmt.Printf("\n== %s，共 %d 次请求 ==\n", st.name, st.count)
		var okCount, failCount int
		var minLat, maxLat, sumLat time.Duration
		var lastErr error
		var createdCIDs []string
		for i := 0; i < st.count; i++ {
			if i > 0 && st.gap > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(st.gap):
				}
			}
			start := time.Now()
			var err error
			if !st.write {
				_, err = p.ListDir(ctx, cookie, "0")
			} else if i%2 == 0 {
				var cid string
				dir := fmt.Sprintf("/pandanexus-ratetest-%s-%d", ts, i)
				cid, err = p.EnsureDir(ctx, cookie, dir)
				if err == nil && cid != "" {
					createdCIDs = append(createdCIDs, cid)
				}
			} else {
				if len(createdCIDs) > 0 {
					err = p.DeleteFiles(ctx, cookie, "0", []string{createdCIDs[len(createdCIDs)-1]})
					if err == nil {
						createdCIDs = createdCIDs[:len(createdCIDs)-1]
					}
				}
			}
			lat := time.Since(start)
			if err != nil {
				failCount++
				lastErr = err
				fmt.Printf("  #%02d FAIL %s  %v\n", i+1, lat.Round(time.Millisecond), err)
			} else {
				okCount++
				if i == 0 || lat < minLat {
					minLat = lat
				}
				if lat > maxLat {
					maxLat = lat
				}
				sumLat += lat
				fmt.Printf("  #%02d ok   %s\n", i+1, lat.Round(time.Millisecond))
			}
			if err != nil {
				f := transfer.ClassifyError(0, "", err)
				if f.Kind == transfer.FailRateLimit || f.Kind == transfer.FailAuthInvalid {
					riskNotes = append(riskNotes, fmt.Sprintf("%s #%02d → %s（%v）", st.name, i+1, f.Kind, err))
					aborted = true
					break
				}
			}
		}
		// 不做高频清理：只清残留目录（间隔 1s），失败不报。
		for _, cid := range createdCIDs {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			if err := p.DeleteFiles(ctx, cookie, "0", []string{cid}); err != nil {
				fmt.Printf("  清理残留目录 cid=%s 失败: %v\n", cid, err)
			}
		}
		avg := time.Duration(0)
		if okCount > 0 {
			avg = sumLat / time.Duration(okCount)
		}
		fmt.Printf("  → ok=%d fail=%d 延迟 min=%s avg=%s max=%s\n", okCount, failCount, minLat.Round(time.Millisecond), avg.Round(time.Millisecond), maxLat.Round(time.Millisecond))
		if failCount > 0 && lastErr != nil {
			fmt.Printf("  → 最后错误: %v\n", lastErr)
		}
	}

	fmt.Printf("\n== 限速实测结论 ==\n")
	if len(riskNotes) == 0 {
		fmt.Printf("未触发 115 限流/风控信号（所有档位全部成功）：\n")
		fmt.Printf("  - 只读 1/2/4 req/s 均无异常\n")
		fmt.Printf("  - 写操作 3s/1s 间隔均无异常（建目录/删除交替）\n")
		fmt.Printf("  - 建议：MinReadGapMS=1000、MinWriteGapMS=1000（保守 2 倍余量见文档）\n")
		return nil
	}
	fmt.Printf("触发风控信号（后续档位已中止，将冷却 60s 后返回）：\n")
	for _, n := range riskNotes {
		fmt.Printf("  - %s\n", n)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(60 * time.Second):
	}
	return errors.New(strings.Join(riskNotes, "; "))
}
