package report

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// SnapshotOptions 是真实快照采集的输入。
// ProxySummary 由调用方（server/CLI）提供已脱敏摘要：只含节点数/策略组数/规则数，
// 不得放入订阅内容、节点地址或任何凭据。
type SnapshotOptions struct {
	Config       config.Config
	Store        *store.Store
	ProxySummary string
}

// CollectSnapshot 采集真实配置快照（BR-11.4）：
// 中枢配置、Emby 关键开关（不变量相关）、暴露面清单、分类规则、代理订阅脱敏摘要。
// 返回的快照已统一过 Redact：凭据绝不进快照（BR-R5）。
func CollectSnapshot(ctx context.Context, opts SnapshotOptions) Snapshot {
	// 先走 Config.Redacted()（屏蔽 proxy.url/各 API Key/Cookie 等非键名规则字段），再统一 Redact。
	rc := opts.Config.Redacted()

	central := map[string]any{
		"data_dir":        rc.Data.Dir,
		"media_root":      rc.Media.Root,
		"server_addr":     rc.Server.Addr,
		"server_base_url": rc.Server.BaseURL,
		"server_lan_url":  rc.Server.LanBaseURL,
		"server_wan_url":  rc.Server.WanBaseURL,
		"gateway_addr":    rc.Gateway.Addr,
		"gateway_hub":     rc.Gateway.Hub,
		"emby_base_url":   rc.Emby.BaseURL,
		"health": map[string]any{
			"enabled":                 rc.Health.Enabled,
			"alive_interval_sec":      rc.Health.AliveIntervalSec,
			"function_interval_sec":   rc.Health.FunctionIntervalSec,
			"deep_interval_sec":       rc.Health.DeepIntervalSec,
			"record_retention_days":   rc.Health.RecordRetentionDays,
			"invalid_ratio_threshold": rc.Health.InvalidRatioThreshold,
		},
		"patrol": map[string]any{
			"enabled":      rc.Patrol.Enabled,
			"interval_sec": rc.Patrol.IntervalSec,
			"sample":       rc.Patrol.Sample,
		},
		"guard": map[string]any{
			"enabled":      rc.Guard.Enabled,
			"interval_sec": rc.Guard.IntervalSec,
		},
		"playback": map[string]any{
			"base_url":            rc.Playback.BaseURL,
			"disable_writeback":   rc.Playback.DisableWriteback,
			"invalid_alert_ratio": rc.Playback.InvalidAlertRatio,
		},
		"capacity": map[string]any{
			"enabled":               rc.Capacity.Enabled,
			"interval":              rc.Capacity.Interval.String(),
			"quota_ttl":             rc.Capacity.QuotaTTL.String(),
			"disk_warn_percent":     rc.Capacity.DiskWarnPercent,
			"disk_critical_percent": rc.Capacity.DiskCriticalPercent,
			"quota_probe": map[string]any{
				"p115":  rc.Capacity.QuotaProbe.P115,
				"quark": rc.Capacity.QuotaProbe.Quark,
			},
		},
		"exposure": map[string]any{
			"ssh_addr":   rc.Exposure.SSHAddr,
			"ssh_public": rc.Exposure.SSHPublic,
		},
		"metadata": map[string]any{
			"enabled":            rc.Metadata.Enabled,
			"scrape_on_organize": rc.Metadata.ScrapeOnOrganize,
		},
		"library": map[string]any{
			"auto_index": rc.Library.AutoIndex,
		},
		"organize": map[string]any{
			"enabled":      rc.Organize.Enabled,
			"threshold":    rc.Organize.Threshold,
			"inbox_dir":    rc.Organize.InboxDir,
			"rules_file":   rc.Organize.RulesFile,
			"scan_seconds": rc.Organize.ScanIntervalSec,
		},
		"proxy": map[string]any{
			"url":        rc.Proxy.URL,
			"routes":     rc.Proxy.Routes,
			"controller": rc.Proxy.Controller,
			"group":      rc.Proxy.Group,
		},
		"upstream": map[string]any{
			"enabled":        rc.Upstream.Enabled,
			"interval_hours": rc.Upstream.IntervalHours,
		},
		"notifier": map[string]any{
			"astrbot_enabled":  rc.Notifier.AstrBot.Enabled,
			"astrbot_base_url": rc.Notifier.AstrBot.BaseURL,
		},
	}

	embySwitches := map[string]any{
		"base_url":        rc.Emby.BaseURL,
		"library_refresh": rc.Emby.LibraryRefresh,
		"prewarm":         rc.Emby.Prewarm,
		"media_mount":     rc.Emby.MediaMount,
		"guard_enabled":   rc.Guard.Enabled,
		"guard_interval":  rc.Guard.IntervalSec,
	}

	var exposures []string
	var classify []string
	if opts.Store != nil {
		// 暴露面清单：真源是 store.exposure_item（BR-10.5）。
		if items, err := opts.Store.ListExposureItems(ctx); err == nil {
			for _, it := range items {
				exposures = append(exposures, fmt.Sprintf("%s addr=%s public=%t auth=%s risk=%s",
					it.Service, it.Addr, it.PublicVisible, it.AuthState, it.RiskLevel))
			}
		}
		// 分类规则：真源是 store.organize_rule（BR-3）。
		if rules, err := opts.Store.ListOrganizeRules(ctx); err == nil {
			for _, r := range rules {
				classify = append(classify, fmt.Sprintf("%s: %s -> %s (enabled=%t)", r.Name, r.WhenJSON, r.Target, r.Enabled))
			}
		}
		// 不变量最新观测值（Emby 关键开关的实测面，来自 guard 写入的 invariant_check；
		// 只留不变量 → 最新 verdict，不落任何凭据）。
		if checks, err := opts.Store.LatestInvariantChecks(ctx, ""); err == nil {
			seen := map[string]bool{}
			observed := map[string]any{}
			for _, c := range checks {
				if seen[c.Invariant] {
					continue // 查询按 id DESC，首条即最新
				}
				seen[c.Invariant] = true
				observed[c.Invariant] = c.Verdict
			}
			embySwitches["observed_verdicts"] = observed
		}
	}
	sort.Strings(exposures)
	if len(exposures) == 0 {
		exposures = []string{}
	}
	sort.Strings(classify)
	if len(classify) == 0 {
		classify = []string{fmt.Sprintf("（空；播种文件 rules_file=%q，阈值 threshold=%.2f，inbox=%q）",
			rc.Organize.RulesFile, rc.Organize.Threshold, rc.Organize.InboxDir)}
	}

	proxySummary := strings.TrimSpace(opts.ProxySummary)
	if proxySummary == "" {
		proxySummary = fmt.Sprintf("节点数/策略组数/规则数不可用（控制口未配置或不可达）；分流路由数=%d", len(rc.Proxy.Routes))
	}

	snap := Snapshot{
		Central:      redactMap(central),
		EmbySwitches: redactMap(embySwitches),
		Exposures:    exposures,
		Classify:     classify,
		ProxySummary: proxySummary,
	}
	return snap
}

// redactMap 对 map 做 Redact（保证返回 map[string]any 不为 nil）。
func redactMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	if out, ok := Redact(m).(map[string]any); ok {
		return out
	}
	return map[string]any{}
}
