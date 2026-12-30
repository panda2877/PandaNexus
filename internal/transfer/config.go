package transfer

import (
	"log"
	"strings"
	"time"

	"pandanexus/internal/config"
)

// FromConfig 把静态配置里的 transfer / netdisk 段映射为服务运行参数（BR-2 §6 数值待实测回填）。
func FromConfig(c config.Transfer, nd config.Netdisk) Config {
	cfg := DefaultConfig()
	if len(c.BackoffSec) > 0 {
		cfg.Backoff = make([]time.Duration, 0, len(c.BackoffSec))
		for _, s := range c.BackoffSec {
			if s > 0 {
				cfg.Backoff = append(cfg.Backoff, time.Duration(s)*time.Second)
			}
		}
	}
	if c.MaxAttempts > 0 {
		cfg.MaxAttempts = c.MaxAttempts
	}
	if c.MinWriteGapMS > 0 {
		cfg.MinWriteInterval = time.Duration(c.MinWriteGapMS) * time.Millisecond
	}
	if c.MinReadGapMS > 0 {
		cfg.MinReadGap = time.Duration(c.MinReadGapMS) * time.Millisecond
	}
	if c.ReadConcurrency > 0 {
		cfg.ReadConcurrency = c.ReadConcurrency
	}
	if c.PartSizeMB > 0 {
		cfg.PartSize = c.PartSizeMB << 20
	}
	if c.QuarkTempDir != "" {
		cfg.QuarkTempDir = c.QuarkTempDir
	}
	if id := strings.TrimSpace(nd.P115OrganizeCID); id != "" {
		cfg.P115OrganizeCID = id
	}
	if c.PollIntervalSec > 0 {
		cfg.PollInterval = time.Duration(c.PollIntervalSec) * time.Second
	}
	if c.CrossPanFailThreshold > 0 {
		cfg.CrossPanFailThreshold = c.CrossPanFailThreshold
	}
	// 夜间窗口解析失败**不静默**：写错时区名等会退化成「不限制」= 7×24 全天转存，
	// 限速保护凭空消失（BR-R1 风控优先）。这里明确记日志（配置加载期的 Validate 也会拦）。
	if strings.TrimSpace(c.NightWindow) != "" {
		nw, err := ParseNightWindowIn(c.NightWindow, c.NightWindowTZ)
		if err != nil {
			log.Printf("transfer: 夜间窗口配置无效（night_window=%q night_window_tz=%q），按「不限制」处理: %v",
				c.NightWindow, c.NightWindowTZ, err)
		} else {
			cfg.NightWindow = nw
		}
	}
	return cfg
}
