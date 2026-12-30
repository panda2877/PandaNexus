package transfer

import (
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
	if nw, err := ParseNightWindowIn(c.NightWindow, c.NightWindowTZ); err == nil {
		cfg.NightWindow = nw
	}
	return cfg
}
