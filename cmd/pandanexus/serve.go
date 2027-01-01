package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"pandanexus/internal/capacity"
	"pandanexus/internal/config"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/patrol"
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
	// BR-1：启动时把配置来源清单同步进 source 表（Upsert + 保留用户启停设置）。
	if err := srv.SyncSources(ctx); err != nil {
		log.Printf("serve: 同步检索来源失败: %v", err)
	}
	log.Printf("serve: 检索来源已配置 %d 个（search.sources）", len(cfg.Search.Sources))
	// BR-1 §7.3 检索历史保留期：默认 90 天（search.history_days，0/负数不清理），启动清一次 + 每日定时。
	if days := cfg.Search.HistoryDays; days > 0 {
		cleanup := func() {
			cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
			n, err := st.CleanupSearchHistoryBefore(ctx, cutoff)
			if err != nil {
				log.Printf("serve: 清理检索历史失败: %v", err)
			} else if n > 0 {
				log.Printf("serve: 已清理 %d 条超过保留期（%d 天）的检索历史", n, days)
			}
		}
		cleanup()
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cleanup()
				}
			}
		}()
		log.Printf("serve: 检索历史保留期 %d 天（启动与每日各清理一次，search.history_days）", days)
	}
	// BR-7 V-5b probe_record 保留期：默认 30 天（health.record_retention_days，<=0 不清理），启动清一次 + 每日定时。
	if days := cfg.Health.RecordRetentionDays; days > 0 {
		cleanup := func() {
			cutoff := time.Now().UTC().AddDate(0, 0, -days)
			n, err := st.DeleteProbeRecordsBefore(ctx, cutoff)
			if err != nil {
				log.Printf("serve: 清理 probe_record 失败: %v", err)
			} else if n > 0 {
				log.Printf("serve: 已清理 %d 条超过保留期（%d 天）的 probe_record", n, days)
			}
		}
		cleanup()
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cleanup()
				}
			}
		}()
		log.Printf("serve: probe_record 保留期 %d 天（启动与每日各清理一次，health.record_retention_days）", days)
	}
	// BR-11 报告留存：raw 默认 7 天 / 摘要默认 90 天 / 总量默认 200MB（report.*，<=0 表示不清理/不限），
	// 仿照 probe_record 保留期：启动清一次 + 每日定时，ctx 取消自动退出；
	// 清理同步删 report/report_artifact 过期行，并把当前生效策略写入 retention_policy。
	if rep := srv.Report(); rep != nil {
		cleanup := func() {
			if err := rep.EnforceRetention(ctx); err != nil {
				log.Printf("serve: 报告留存清理失败: %v", err)
			}
		}
		cleanup()
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cleanup()
				}
			}
		}()
		log.Printf("serve: 报告留存 raw=%d 天 摘要=%d 天 总量上限=%d 字节（启动与每日各清理一次，report.*；<=0 表示不清理/不限）",
			cfg.Report.RawRetentionDays, cfg.Report.SummaryRetentionDays, cfg.Report.MaxTotalBytes)
	}
	// BR-5 步骤 5（B-5.1）：低频巡检（到期续期 + 样本抽检 + 探针落库/报告页），BR-R1 节流。
	if cfg.Patrol.Enabled {
		if lib := srv.Library(); lib != nil {
			pcfg := patrol.FromConfig(cfg.Patrol, cfg.Playback.DefaultUA)
			// BR-5.4：失效比例告警接共享告警管理器（BR-7 通道已配则真发通知，否则只落 alert_state）
			// 与阈值配置（playback.invalid_alert_ratio）。
			if mgr := srv.Alerts(); mgr != nil {
				pcfg.Alerts = mgr
			}
			pcfg.InvalidRatioThreshold = cfg.Playback.InvalidAlertRatio
			pcfg.AutoHeal = true
			pt := patrol.New(st, lib, srv.Report(), pcfg)
			go pt.Loop(ctx)
			log.Printf("serve: 低频巡检已启用（轮间隔 %ds，每轮抽检 %d 条，取链/探测节流 %dms 起抖动 %.0f%%）",
				cfg.Patrol.IntervalSec, cfg.Patrol.Sample, cfg.Patrol.MinGapMS, cfg.Patrol.Jitter*100)
		} else {
			log.Printf("serve: 未绑定 115 凭据，巡检不启动")
		}
	}
	// BR-7 周期巡检：存活 60s / 功能 5min / 深探测 10min（配置可覆盖，失败指数退避 BR-R1）。
	if cfg.Health.Enabled {
		if hl := srv.HealthLoop(); hl != nil {
			go hl.Loop(ctx)
			log.Printf("serve: 健康周期巡检已启用（alive=%ds function=%ds deep=%ds backoff=%ds..%ds）",
				cfg.Health.AliveIntervalSec, cfg.Health.FunctionIntervalSec, cfg.Health.DeepIntervalSec,
				cfg.Health.BackoffBaseSec, cfg.Health.BackoffMaxSec)
		} else {
			log.Printf("serve: 健康周期巡检未构造，跳过启动")
		}
	}
	// BR-9 容量与配额采集：宿主盘/索引体积每轮都采，网盘配额按 quota_ttl 缓存（BR-R1：窗口内不重复调，
	// 失败也计窗口）；115 与夸克各自复用 server 的共享节流/冷却/风控回调（冷却中不请求、命中风控升档告警）。
	// capacity.quota_probe 按供应商门控（默认全关）：false 的一方不发任何网盘请求。
	// 端点与字段均为推断、未经 M-11 真机核对；夸克已实测命中，可单独开。
	if cfg.Capacity.Enabled {
		var p115Probe, quarkProbe capacity.QuotaProvider
		if cfg.Capacity.QuotaProbe.P115 {
			inCooldown, wait, onRateLimit := srv.P115QuotaThrottle()
			p115Probe = &capacity.P115Quota{
				Client:      netdisk.NewP115(),
				Cookie:      func(ctx context.Context) string { return srv.NetdiskCookie(ctx, "p115") },
				InCooldown:  inCooldown,
				Wait:        wait,
				OnRateLimit: onRateLimit,
			}
		} else {
			p115Probe = capacity.DisabledQuota("115 配额探测未启用（capacity.quota_probe.p115=false，端点与字段待 M-11 真机实测）")
		}
		if cfg.Capacity.QuotaProbe.Quark {
			inCooldown, wait, onRateLimit := srv.QuarkQuotaThrottle()
			quarkProbe = &capacity.QuarkQuota{
				Client:      netdisk.NewQuark(),
				Cookie:      func(ctx context.Context) string { return srv.NetdiskCookie(ctx, "quark") },
				InCooldown:  inCooldown,
				Wait:        wait,
				OnRateLimit: onRateLimit,
			}
		} else {
			quarkProbe = capacity.DisabledQuota("夸克配额探测未启用（capacity.quota_probe.quark=false）")
		}
		capSvc := capacity.NewService(st, p115Probe, quarkProbe,
			srv.Alerts(), cfg.Media.Root,
			capacity.Config{
				QuotaTTL:        cfg.Capacity.QuotaTTL,
				WarnPercent:     cfg.Capacity.DiskWarnPercent,
				CriticalPercent: cfg.Capacity.DiskCriticalPercent,
			},
		)
		go capSvc.Loop(ctx, cfg.Capacity.Interval)
		log.Printf("serve: 容量采集已启用（每 %s 一轮，配额缓存 %s，阈值 warning ≥%.0f%% / critical ≥%.0f%%，配额探测 p115=%v quark=%v）",
			cfg.Capacity.Interval, cfg.Capacity.QuotaTTL, cfg.Capacity.DiskWarnPercent,
			cfg.Capacity.DiskCriticalPercent, cfg.Capacity.QuotaProbe.P115, cfg.Capacity.QuotaProbe.Quark)
	}
	// BR-1 §8 上游来源变更提示：低频定时同步（默认每日），启动即跑一次但不阻塞启动；
	// 失败只记日志不崩，ctx 取消时优雅退出。
	if cfg.Upstream.Enabled && len(cfg.Upstream.Feeds) > 0 {
		go srv.UpstreamLoop(ctx)
		log.Printf("serve: 上游来源变更提示同步已启用（每 %d 小时，%d 个订阅源）",
			cfg.Upstream.IntervalHours, len(cfg.Upstream.Feeds))
	}
	// 来源后台探活与自动停用/恢复（低频，默认 30 分钟一轮，可配置关闭）。
	if cfg.Search.SourceProbeIntervalSec > 0 {
		go srv.SourceProbeLoop(ctx)
		log.Printf("serve: 检索来源后台探活已启用（每 %ds，自动停用阈值：%dh 或 %d 次失败，复活间隔 %ds）",
			cfg.Search.SourceProbeIntervalSec, cfg.Search.AutoDisableAfterHours, cfg.Search.AutoDisableFailCount, cfg.Search.SourceReviveIntervalSec)
	}
	// BR-2 转存 worker：全局单写串行 + 限速/风控（状态全落库，重启从库恢复）。
	if ts := srv.Transfer(); ts != nil {
		go ts.Loop(ctx)
		log.Printf("serve: 转存 worker 已启动（轮询 %ds，写间隔 %dms，分片 %dMB）",
			cfg.Transfer.PollIntervalSec, cfg.Transfer.MinWriteGapMS, cfg.Transfer.PartSizeMB)
		if nw := ts.NightWindow(); nw.Enabled {
			tz := "服务器本地时区"
			if nw.Loc != nil {
				tz = nw.Loc.String()
			}
			log.Printf("serve: 夜间窗口 %s（%s）：窗口外不启动新任务", nw.String(), tz)
		}
	}
	// BR-4 元数据刮削：常驻 worker 串行消费队列；出网不可达整队挂起，恢复后自动续跑。
	// W-13：刮削落定后自动入库（library.auto_index）；关掉则只留 CLI 手动入库。
	if ms := srv.Metadata(); ms != nil {
		go ms.Loop(ctx, time.Duration(cfg.Metadata.ResumeIntervalSec)*time.Second)
		log.Printf("serve: 刮削 worker 已启动（恢复探测 %ds，最小间隔 %dms，连续失败阈值 %d，刮削落定自动入库 %v）",
			cfg.Metadata.ResumeIntervalSec, cfg.Metadata.MinGapMS, cfg.Metadata.FailThreshold, cfg.Library.AutoIndex)
	}
	// BR-8 不变量守护：周期校验（INV-1/2/3/4），破坏时 critical 告警。
	if g := srv.Guard(); g != nil && cfg.Guard.Enabled {
		go g.Loop(ctx, time.Duration(cfg.Guard.IntervalSec)*time.Second)
		log.Printf("serve: 不变量守护已启动（间隔 %ds）", cfg.Guard.IntervalSec)
	}
	// BR-3 整理与分类：常驻扫描待整理目录（阈值/规则可配置；主触发为 BR-2 转存完成事件）。
	if cfg.Organize.Enabled && srv.Organize() != nil {
		go srv.Organize().ScanLoop(ctx, time.Duration(cfg.Organize.ScanIntervalSec)*time.Second)
		log.Printf("serve: 整理扫描已启用（待整理目录 %q（cid 兜底 %s，实际以 /netdisk 页面选择的 app_setting 为准），递归深度 %d，间隔 %ds，阈值 %.2f）",
			cfg.Organize.InboxDir, cfg.Netdisk.P115OrganizeCID, cfg.Organize.MaxSubdirDepth, cfg.Organize.ScanIntervalSec, cfg.Organize.Threshold)
	}
	listen := cfg.Server.Addr
	if *addr != "" {
		listen = *addr
	}
	log.Printf("pandanexus %s 启动：监听 %s，数据 %s，媒体库 %s", version, listen, cfg.Data.Dir, cfg.Media.Root)
	return srv.Run(ctx, listen)
}
