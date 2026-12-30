package config

import (
	"path/filepath"
	"testing"
)

// TestExampleConfigParses 守住 deploy/config.example.yaml 能通过 YAML 解析并落到结构体。
// 背景：2026-12-30 合并冲突把一行 `<<<<<<< HEAD` 留在了 example 里（已提交），
// 导致示例配置不是合法 YAML——单测/verify 都只读自己的临时配置，没人会发现。这里补一道闸。
func TestExampleConfigParses(t *testing.T) {
	path := filepath.Join("..", "..", "deploy", "config.example.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("deploy/config.example.yaml 解析失败：%v", err)
	}
	// 抽查跨 BR 的关键段落是否都还在（防止冲突合并时整段被吃掉）。
	if !cfg.Health.Enabled {
		t.Errorf("example 缺少 health.enabled=true")
	}
	if !cfg.Guard.Enabled || cfg.Guard.IntervalSec != 60 {
		t.Errorf("guard 默认值期望 enabled=true interval_sec=60，实际 enabled=%v interval=%d",
			cfg.Guard.Enabled, cfg.Guard.IntervalSec)
	}
	if cfg.Health.AliveIntervalSec != 60 || cfg.Health.FunctionIntervalSec != 300 || cfg.Health.DeepIntervalSec != 600 {
		t.Errorf("health 周期默认值变了：alive=%d function=%d deep=%d",
			cfg.Health.AliveIntervalSec, cfg.Health.FunctionIntervalSec, cfg.Health.DeepIntervalSec)
	}
	if cfg.Organize.StuckThresholdSec != 3600 {
		t.Errorf("organize.stuck_threshold_sec 期望 3600，实际 %d", cfg.Organize.StuckThresholdSec)
	}
	if cfg.Transfer.CrossPanFailThreshold != 3 {
		t.Errorf("transfer.crosspan_fail_threshold 期望 3，实际 %d", cfg.Transfer.CrossPanFailThreshold)
	}
	if cfg.Playback.InvalidAlertRatio != 0.01 {
		t.Errorf("playback.invalid_alert_ratio 期望 0.01，实际 %v", cfg.Playback.InvalidAlertRatio)
	}
}
