package config

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/search"
)

func TestLoadDefaultsAndRedact(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("server:\n  addr: 0.0.0.0:9000\nnetdisk:\n  p115_cookie: SECRET115\n  quark_cookie: SECRETQ\ntmdb:\n  api_key: SECRETTMDB\nemby:\n  api_key: SECRETEMBY\nproxy:\n  url: http://u:p@127.0.0.1:7890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Server.Addr != "0.0.0.0:9000" {
		t.Errorf("addr = %q", c.Server.Addr)
	}
	if c.Data.Dir != "/opt/pandanexus/data" || c.Media.Root != "/opt/pandanexus/media" {
		t.Errorf("defaults not applied: %+v %+v", c.Data, c.Media)
	}
	if c.Organize.Threshold != 0.5 || c.TMDB.FallbackLang != "en-US" {
		t.Errorf("defaults: %+v %+v", c.Organize, c.TMDB)
	}
	r := c.Redacted()
	for _, s := range []string{r.Netdisk.P115Cookie, r.Netdisk.QuarkCookie, r.TMDB.APIKey, r.Emby.APIKey, r.Proxy.URL} {
		if s != "***" {
			t.Errorf("not redacted: %q", s)
		}
	}
	if c.Netdisk.P115Cookie != "SECRET115" {
		t.Errorf("original mutated")
	}
}

// TestGuardIntervalDefault60 BR-8 需求验收：破坏后 1 分钟内告警（比 BR-A8 ≤5 分钟更严），默认 60s。
func TestGuardIntervalDefault60(t *testing.T) {
	if d := Default(); !d.Guard.Enabled || d.Guard.IntervalSec != 60 {
		t.Fatalf("Default().Guard = %+v, want enabled=true interval_sec=60", d.Guard)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("server:\n  addr: 0.0.0.0:9000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Guard.Enabled || c.Guard.IntervalSec != 60 {
		t.Errorf("Load 回填后 Guard = %+v, want enabled=true interval_sec=60", c.Guard)
	}
}

// TestMetadataAssetsDefaultsOff BR-4 §3：附加图片（logo/剧照/演员头像）默认全部关闭，
// 保持既有部署行为不变；只给数量上限的缺省值。
func TestMetadataAssetsDefaultsOff(t *testing.T) {
	c := Default()
	a := c.Metadata.Assets
	if a.Enabled || a.Logo || a.Stills || a.PersonHeadshots {
		t.Errorf("附加图片默认应全部关闭: %+v", a)
	}
	if a.MaxStills != 3 || a.MaxHeadshots != 5 {
		t.Errorf("数量上限缺省值不对: %+v", a)
	}
}

// TestMetadataAssetsLoad 读取 metadata.assets 段：开关按配置生效，数量上限缺失时兜底。
func TestMetadataAssetsLoad(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	body := "metadata:\n  assets:\n    enabled: true\n    logo: true\n    stills: true\n    person_headshots: true\n    max_stills: 5\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	a := c.Metadata.Assets
	if !a.Enabled || !a.Logo || !a.Stills || !a.PersonHeadshots {
		t.Errorf("开关未生效: %+v", a)
	}
	if a.MaxStills != 5 {
		t.Errorf("max_stills = %d, want 5", a.MaxStills)
	}
	if a.MaxHeadshots != 5 {
		t.Errorf("max_headshots 未兜底 = %d, want 5", a.MaxHeadshots)
	}
	// 显式写 0/负数 → 回落到缺省值。
	c2 := Default()
	c2.Metadata.Assets.MaxStills = 0
	c2.Metadata.Assets.MaxHeadshots = -1
	c2.ApplyDefaults()
	if c2.Metadata.Assets.MaxStills != 3 || c2.Metadata.Assets.MaxHeadshots != 5 {
		t.Errorf("ApplyDefaults 未兜底: %+v", c2.Metadata.Assets)
	}
	if c2.Metadata.Assets.Enabled {
		t.Errorf("ApplyDefaults 不应打开附加图片开关")
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	c.Server.Addr = "not-an-addr"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "server.addr") {
		t.Errorf("want addr error, got %v", err)
	}
	c = Default()
	c.Media.Root = ""
	if err := c.Validate(); err == nil {
		t.Errorf("want media.root error")
	}
	// 未知字段或空文件：空文件应当能套默认
	dir := t.TempDir()
	p := filepath.Join(dir, "empty.yaml")
	_ = os.WriteFile(p, nil, 0o600)
	cc, err := Load(p)
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if cc.Server.Addr == "" || cc.DBPath() == "" {
		t.Errorf("empty config defaults missing")
	}
}

func TestDefaultSourcesIncludeTGChannel(t *testing.T) {
	// BR-1：默认来源清单应包含 tg-channel 条目。2026-12-30 实测：开放预览且回盘多的频道
	// （QuarkShare 夸克 / yunpanxunlei 迅雷）默认启用；未开放预览的频道（quanku123 /
	// Aliyundrive_Share）保留停用示例，抓取时会明确报错（BR-R3）。
	c := Default()
	var tgSources []SearchSource
	for _, s := range c.Search.Sources {
		if s.Kind == "tg-channel" {
			tgSources = append(tgSources, s)
		}
	}
	if len(tgSources) < 4 {
		t.Fatalf("default sources contain %d tg-channel entries, want >= 4", len(tgSources))
	}
	enabledByDefault := map[string]bool{"tg-quarkshare": true, "tg-yunpanxunlei": true}
	for _, s := range tgSources {
		if !strings.Contains(s.URL, "t.me/s/") {
			t.Errorf("tg-channel %s url = %q, want t.me/s/ preview page", s.Name, s.URL)
		}
		if s.Priority < 20 || s.Priority > 30 {
			t.Errorf("tg-channel %s priority = %d, want 20-30", s.Name, s.Priority)
		}
		if s.Enabled != enabledByDefault[s.Name] {
			t.Errorf("tg-channel %s enabled = %v, want %v", s.Name, s.Enabled, enabledByDefault[s.Name])
		}
	}
	// 聚合器能从默认清单正确构建（不要求真实网络）：tg-channel 预览抓取适配器非 nil。
	specs := make([]search.SourceSpec, 0, len(c.Search.Sources))
	for _, s := range c.Search.Sources {
		specs = append(specs, search.SourceSpec{Name: s.Name, Kind: s.Kind, URL: s.URL,
			Priority: s.Priority, Tags: s.Tags, Enabled: s.Enabled, Options: s.Options})
	}
	srcs := search.BuildSources(specs, http.DefaultClient)
	var tgBuilt []search.Source
	for _, s := range srcs {
		if s.Meta().Kind == "tg-channel" {
			tgBuilt = append(tgBuilt, s)
		}
	}
	if len(tgBuilt) != len(tgSources) {
		t.Fatalf("tg-channel built = %d, want %d", len(tgBuilt), len(tgSources))
	}
	for _, s := range tgBuilt {
		m := s.Meta()
		if m.Enabled != enabledByDefault[m.Name] {
			t.Errorf("tg-channel %s enabled = %v, want %v", m.Name, m.Enabled, enabledByDefault[m.Name])
		}
		if m.Priority < 20 || m.Priority > 30 {
			t.Errorf("tg-channel %s built priority = %d, want 20-30", m.Name, m.Priority)
		}
	}
	// 聚合器能从含 tg-channel 的默认清单正确构建（store 为 nil，不触库、不联网）。
	agg := search.New(nil, srcs, search.Config{})
	if agg == nil {
		t.Fatal("aggregator build failed")
	}
}

func TestUpstreamDefaultsAndOverrides(t *testing.T) {
	c := Default()
	if !c.Upstream.Enabled || c.Upstream.IntervalHours != 24 {
		t.Errorf("upstream defaults = %+v", c.Upstream)
	}
	if len(c.Upstream.Feeds) != 2 {
		t.Fatalf("default feeds=%d want 2", len(c.Upstream.Feeds))
	}
	if c.Upstream.Feeds[0].Repo != "wu529778790/panhub.shenzjd.com" || c.Upstream.Feeds[1].Repo != "Prowlarr/Indexers" {
		t.Errorf("default feed repos = %+v", c.Upstream.Feeds)
	}
	// 配置文件覆盖间隔与订阅源；url 留空按 GitHub 默认分支 commits.atom 派生。
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("upstream:\n  interval_hours: 6\n  feeds:\n    - repo: foo/bar\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cc, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cc.Upstream.IntervalHours != 6 || len(cc.Upstream.Feeds) != 1 {
		t.Fatalf("upstream override = %+v", cc.Upstream)
	}
	if cc.Upstream.Feeds[0].URL != "https://github.com/foo/bar/commits.atom" {
		t.Errorf("derived feed url = %q", cc.Upstream.Feeds[0].URL)
	}
}

// TestSearchHistoryDaysDefaultAndDisable 覆盖检索历史保留期（BR-1 §7.3）：
// 默认 90 天；显式配 0 表示不清理（不被 ApplyDefaults 回填）；显式配其它天数生效。
func TestSearchHistoryDaysDefaultAndDisable(t *testing.T) {
	if got := Default().Search.HistoryDays; got != 90 {
		t.Fatalf("default search.history_days = %d want 90", got)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("search:\n  history_days: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c0, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c0.Search.HistoryDays != 0 {
		t.Fatalf("explicit 0 got %d want 0（不清理）", c0.Search.HistoryDays)
	}
	p2 := filepath.Join(dir, "config2.yaml")
	if err := os.WriteFile(p2, []byte("search:\n  history_days: 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c30, err := Load(p2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c30.Search.HistoryDays != 30 {
		t.Fatalf("override 30 got %d", c30.Search.HistoryDays)
	}
	// 未配置该键时保持默认 90。
	p3 := filepath.Join(dir, "config3.yaml")
	if err := os.WriteFile(p3, []byte("server:\n  addr: 127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c90, err := Load(p3)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c90.Search.HistoryDays != 90 {
		t.Fatalf("unset history_days got %d want 90", c90.Search.HistoryDays)
	}
}

// TestHealthRecordRetentionDaysAndProbeTimeoutDefault 覆盖 BR-7 V-5b/V-5c/V-5e：
// health.probe_timeout_sec 默认 8（V-5e 由 3 回调）；health.fail_alert_threshold 默认 2；
// health.record_retention_days 默认 30，显式 0 表示不清理（不被回填），显式其它天数生效。
func TestHealthRecordRetentionDaysAndProbeTimeoutDefault(t *testing.T) {
	if got := Default().Health.ProbeTimeoutSec; got != 8 {
		t.Fatalf("default health.probe_timeout_sec = %d want 8", got)
	}
	if got := Default().Health.FailAlertThreshold; got != 2 {
		t.Fatalf("default health.fail_alert_threshold = %d want 2", got)
	}
	if got := Default().Health.RecordRetentionDays; got != 30 {
		t.Fatalf("default health.record_retention_days = %d want 30", got)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("health:\n  record_retention_days: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c0, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c0.Health.RecordRetentionDays != 0 {
		t.Fatalf("explicit 0 got %d want 0（不清理）", c0.Health.RecordRetentionDays)
	}
	p2 := filepath.Join(dir, "config2.yaml")
	if err := os.WriteFile(p2, []byte("health:\n  record_retention_days: 7\n  probe_timeout_sec: 5\n  fail_alert_threshold: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c7, err := Load(p2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c7.Health.RecordRetentionDays != 7 || c7.Health.ProbeTimeoutSec != 5 || c7.Health.FailAlertThreshold != 1 {
		t.Fatalf("override got retention=%d timeout=%d fail_alert_threshold=%d want 7/5/1", c7.Health.RecordRetentionDays, c7.Health.ProbeTimeoutSec, c7.Health.FailAlertThreshold)
	}
	// 未配置该键时保持默认 30 / 8 / 2。
	p3 := filepath.Join(dir, "config3.yaml")
	if err := os.WriteFile(p3, []byte("server:\n  addr: 127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cDef, err := Load(p3)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cDef.Health.RecordRetentionDays != 30 || cDef.Health.ProbeTimeoutSec != 8 || cDef.Health.FailAlertThreshold != 2 {
		t.Fatalf("unset got retention=%d timeout=%d fail_alert_threshold=%d want 30/8/2", cDef.Health.RecordRetentionDays, cDef.Health.ProbeTimeoutSec, cDef.Health.FailAlertThreshold)
	}
}

func TestEnsureDirs(t *testing.T) {
	c := Default()
	c.Data.Dir = filepath.Join(t.TempDir(), "data")
	c.Media.Root = filepath.Join(t.TempDir(), "media")
	if err := c.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{c.Data.Dir, c.RawDir(), c.ReportsDir(), c.Media.Root} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("dir missing: %s", d)
		}
	}
}

func TestP115OrganizeCIDDefaultAndLoad(t *testing.T) {
	if c := Default(); c.Netdisk.P115OrganizeCID != "0" {
		t.Fatalf("默认 p115_organize_cid 应为 0，得到 %q", c.Netdisk.P115OrganizeCID)
	}
	// 显式配置
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("netdisk:\n  p115_organize_cid: \"123456\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Netdisk.P115OrganizeCID != "123456" {
		t.Fatalf("p115_organize_cid 未加载: %q", c.Netdisk.P115OrganizeCID)
	}
	// 空值回退默认 "0"
	var c2 Config
	c2.ApplyDefaults()
	if c2.Netdisk.P115OrganizeCID != "0" {
		t.Fatalf("空值应回退 0，得到 %q", c2.Netdisk.P115OrganizeCID)
	}
}

func TestOrganizeMaxSubdirDepthDefaults(t *testing.T) {
	if d := Default(); d.Organize.MaxSubdirDepth != 3 {
		t.Fatalf("Default max_subdir_depth = %d, want 3", d.Organize.MaxSubdirDepth)
	}
	// 零值 Config.applyDefaults → 补 3
	var zero Config
	zero.ApplyDefaults()
	if zero.Organize.MaxSubdirDepth != 3 {
		t.Fatalf("zero ApplyDefaults max_subdir_depth = %d, want 3", zero.Organize.MaxSubdirDepth)
	}

	cases := []struct {
		name string
		yaml string
		want int
	}{
		{name: "缺省", yaml: "organize:\n  inbox_dir: 待整理\n", want: 3},
		{name: "显式 -1 仅顶层", yaml: "organize:\n  max_subdir_depth: -1\n", want: 0},
		{name: "显式 2", yaml: "organize:\n  max_subdir_depth: 2\n", want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if c.Organize.MaxSubdirDepth != tc.want {
				t.Fatalf("max_subdir_depth = %d, want %d", c.Organize.MaxSubdirDepth, tc.want)
			}
		})
	}
}

func TestNightWindowValidation(t *testing.T) {
	write := func(yaml string) (Config, error) {
		p := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	base := "organize:\n  inbox_dir: 待整理\nmedia:\n  root: " + t.TempDir() + "\n"
	if _, err := write(base + "transfer:\n  night_window: \"02:00-07:00\"\n"); err != nil {
		t.Fatalf("合法夜间窗口应通过: %v", err)
	}
	if _, err := write(base + "transfer:\n  night_window: \"23:00-06:00\"\n"); err != nil {
		t.Fatalf("跨午夜窗口应通过: %v", err)
	}
	for _, bad := range []string{"02:00", "02:00-02:00", "aa:bb-07:00", "02:00-25:00"} {
		if _, err := write(base + "transfer:\n  night_window: \"" + bad + "\"\n"); err == nil {
			t.Errorf("非法夜间窗口 %q 应报错", bad)
		}
	}
}

func TestNightWindowTZValidation(t *testing.T) {
	write := func(yaml string) (Config, error) {
		p := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	base := "organize:\n  inbox_dir: 待整理\nmedia:\n  root: " + t.TempDir() + "\n"
	if _, err := write(base + "transfer:\n  night_window: \"02:00-08:00\"\n  night_window_tz: \"Asia/Shanghai\"\n"); err != nil {
		t.Fatalf("合法时区应通过: %v", err)
	}
	if _, err := write(base + "transfer:\n  night_window: \"02:00-08:00\"\n  night_window_tz: \"Not/AZone\"\n"); err == nil {
		t.Error("非法时区应报错")
	}
}

// TestServerAccessURLs BR-6：lan_base_url / wan_base_url 默认空、显式值、空回退 base_url。
func TestServerAccessURLs(t *testing.T) {
	// 默认配置：两个字段为空，回退到 base_url；base_url 也空时回退 http://+addr。
	c := Default()
	if c.Server.LanBaseURL != "" || c.Server.WanBaseURL != "" {
		t.Fatalf("默认 lan/wan 应为空: %+v", c.Server)
	}
	c.Server.Addr = "127.0.0.1:8080"
	if got := c.Server.LanBase(); got != "http://127.0.0.1:8080" {
		t.Errorf("默认 lan 回退 addr = %q", got)
	}
	if got := c.Server.WanBase(); got != "http://127.0.0.1:8080" {
		t.Errorf("默认 wan 回退 addr = %q", got)
	}
	c.Server.BaseURL = "https://central.example.com/"
	if got := c.Server.LanBase(); got != "https://central.example.com" {
		t.Errorf("lan 回退 base_url = %q", got)
	}
	if got := c.Server.WanBase(); got != "https://central.example.com" {
		t.Errorf("wan 回退 base_url = %q", got)
	}

	// 显式配置：从 YAML 读取并生效，不回退。
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	body := "server:\n  base_url: http://103.39.66.167:60725\n  lan_base_url: http://172.16.0.13:8080\n  wan_base_url: http://103.39.66.167:60725/\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c2.Server.LanBaseURL != "http://172.16.0.13:8080" || c2.Server.WanBaseURL != "http://103.39.66.167:60725/" {
		t.Errorf("显式值未读取: %+v", c2.Server)
	}
	if got := c2.Server.LanBase(); got != "http://172.16.0.13:8080" {
		t.Errorf("显式 lan = %q", got)
	}
	if got := c2.Server.WanBase(); got != "http://103.39.66.167:60725" {
		t.Errorf("显式 wan（去尾斜杠）= %q", got)
	}
	if got := c2.Server.EntryBaseURL(); got != "http://103.39.66.167:60725" {
		t.Errorf("entry = %q", got)
	}

	// 仅配 base_url：lan/wan 回退 base_url。
	p2 := filepath.Join(dir, "config2.yaml")
	if err := os.WriteFile(p2, []byte("server:\n  base_url: http://example.test:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c3, err := Load(p2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c3.Server.LanBase() != "http://example.test:8080" || c3.Server.WanBase() != "http://example.test:8080" {
		t.Errorf("空回退 base_url 失败: lan=%q wan=%q", c3.Server.LanBase(), c3.Server.WanBase())
	}
}

// BR-5 待办 #4：失效比例告警阈值初值 0.01（1%）经生产实测复核保持。
// 依据：2026-12-30 xibei16g 库 182 条已检测链路全 ok、305 条 probe_record 全 ok、0 条失效；
// 0/305 的 95% 上界 ≈ 0.98%（rule of three），1% 与之相符；182 条规模下 1 条失效 = 0.55%（不告警）、
// 2 条 = 1.10%（告警）。
func TestInvalidAlertRatioDefault(t *testing.T) {
	if got := Default().Playback.InvalidAlertRatio; got != 0.01 {
		t.Fatalf("默认 playback.invalid_alert_ratio = %v，期望 0.01（1%%）", got)
	}

	// 空配置走默认 0.01。
	dir := t.TempDir()
	p := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Playback.InvalidAlertRatio != 0.01 {
		t.Errorf("空配置默认阈值 = %v，期望 0.01", c.Playback.InvalidAlertRatio)
	}

	// 显式写 0 表示「零容忍」，不得被默认值回填覆盖。
	p0 := filepath.Join(dir, "zero.yaml")
	if err := os.WriteFile(p0, []byte("playback:\n  invalid_alert_ratio: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c0, err := Load(p0)
	if err != nil {
		t.Fatalf("Load(zero): %v", err)
	}
	if c0.Playback.InvalidAlertRatio != 0 {
		t.Errorf("显式 0 被改写为 %v", c0.Playback.InvalidAlertRatio)
	}

	// 合法边界 0 与 1 均可通过校验，越界必须报错。
	for _, r := range []float64{0, 0.01, 1} {
		cc := Default()
		cc.Playback.InvalidAlertRatio = r
		if err := cc.Validate(); err != nil {
			t.Errorf("合法阈值 %v 校验失败: %v", r, err)
		}
	}
	for _, r := range []float64{-0.01, 1.01} {
		cc := Default()
		cc.Playback.InvalidAlertRatio = r
		if err := cc.Validate(); err == nil || !strings.Contains(err.Error(), "invalid_alert_ratio") {
			t.Errorf("非法阈值 %v 应报错，got %v", r, err)
		}
	}
}

// TestTrustedProxiesDefaultAndParse 覆盖 BR-5 待办 #5：playback.trusted_proxies 缺省仅回环，
// 支持 CIDR / 单个 IP / IPv6 / 逗号分隔，非法值报错（启动即失败）。
func TestTrustedProxiesDefaultAndParse(t *testing.T) {
	c := Default()
	nets, err := ParseTrustedProxies(c.Playback.TrustedProxies)
	if err != nil {
		t.Fatalf("default parse: %v", err)
	}
	if !IsTrustedProxyAddr("127.0.0.1:5555", nets) || !IsTrustedProxyAddr("[::1]:5555", nets) {
		t.Fatalf("默认白名单应信任回环: %v", c.Playback.TrustedProxies)
	}
	if IsTrustedProxyAddr("203.0.113.7:5555", nets) || IsTrustedProxyAddr("10.0.0.2:5555", nets) {
		t.Fatalf("默认白名单不应信任非回环: %v", c.Playback.TrustedProxies)
	}

	// 合法配置：CIDR、单个 IPv4/IPv6、逗号分隔项。
	dir := t.TempDir()
	p := filepath.Join(dir, "trusted.yaml")
	body := "playback:\n  trusted_proxies:\n    - 10.0.0.0/8\n    - 192.168.1.5\n    - \"2001:db8::/32, 172.16.0.9\"\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cc, err := Load(p)
	if err != nil {
		t.Fatalf("Load trusted: %v", err)
	}
	nets, err = ParseTrustedProxies(cc.Playback.TrustedProxies)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, addr := range []string{"10.1.2.3:1", "192.168.1.5:1", "[2001:db8::5]:1", "172.16.0.9:1"} {
		if !IsTrustedProxyAddr(addr, nets) {
			t.Errorf("应命中白名单: %s", addr)
		}
	}
	if IsTrustedProxyAddr("192.168.1.6:1", nets) {
		t.Errorf("不应命中白名单: 192.168.1.6")
	}

	// 显式空列表 → 不信任任何代理（不被默认值回填）。
	pEmpty := filepath.Join(dir, "empty-list.yaml")
	if err := os.WriteFile(pEmpty, []byte("playback:\n  trusted_proxies: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ce, err := Load(pEmpty)
	if err != nil {
		t.Fatalf("Load empty trusted: %v", err)
	}
	if len(ce.Playback.TrustedProxies) != 0 {
		t.Fatalf("显式 [] 应保持为空，得到 %v", ce.Playback.TrustedProxies)
	}
	nets, err = ParseTrustedProxies(ce.Playback.TrustedProxies)
	if err != nil || len(nets) != 0 {
		t.Fatalf("空列表解析: nets=%v err=%v", nets, err)
	}

	// 非法 CIDR / 非法 IP → Load 报错且指明字段。
	for name, body := range map[string]string{
		"bad-cidr":  "playback:\n  trusted_proxies:\n    - 10.0.0.0/33\n",
		"bad-ip":    "playback:\n  trusted_proxies:\n    - not-an-ip\n",
		"bad-entry": "playback:\n  trusted_proxies:\n    - 10.0.0.0/8\n    - 1.2.3.4/99\n",
	} {
		pp := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(pp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(pp); err == nil || !strings.Contains(err.Error(), "playback.trusted_proxies") {
			t.Errorf("%s: want playback.trusted_proxies error, got %v", name, err)
		}
	}
}

// TestCapacityConfigDefaults BR-9：capacity 段默认 enabled=true、interval=10m、quota_ttl=30m、80/90。
func TestCapacityConfigDefaults(t *testing.T) {
	d := Default().Capacity
	if !d.Enabled || d.Interval != 10*time.Minute || d.QuotaTTL != 30*time.Minute ||
		d.DiskWarnPercent != 80 || d.DiskCriticalPercent != 90 || d.QuotaProbe.P115 || d.QuotaProbe.Quark {
		t.Fatalf("Default().Capacity = %+v，期望 enabled=true interval=10m quota_ttl=30m 80/90，配额探测 p115/quark 均 false", d)
	}
	dir := t.TempDir()
	// 不写 capacity 段 → 保持默认值。
	p := filepath.Join(dir, "default.yaml")
	if err := os.WriteFile(p, []byte("server:\n  addr: 0.0.0.0:9000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Capacity != d {
		t.Errorf("未配置 capacity 段时应为默认值: %+v", c.Capacity)
	}
	// 显式配置 → 按配置生效（duration 支持 5m / 1h 写法）。
	p2 := filepath.Join(dir, "custom.yaml")
	body := "capacity:\n  enabled: false\n  interval: 5m\n  quota_ttl: 1h\n  disk_warn_percent: 70\n  disk_critical_percent: 85\n  quota_probe: true\n"
	if err := os.WriteFile(p2, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p2)
	if err != nil {
		t.Fatalf("Load custom capacity: %v", err)
	}
	want := Capacity{Enabled: false, Interval: 5 * time.Minute, QuotaTTL: time.Hour, DiskWarnPercent: 70, DiskCriticalPercent: 85, QuotaProbe: QuotaProbe{P115: true, Quark: true}}
	if c2.Capacity != want {
		t.Errorf("capacity = %+v，期望 %+v", c2.Capacity, want)
	}
	// 按供应商写法 quota_probe: {p115: false, quark: true}（生产只开夸克）→ 各家独立生效。
	pMap := filepath.Join(dir, "map.yaml")
	if err := os.WriteFile(pMap, []byte("capacity:\n  quota_probe:\n    p115: false\n    quark: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cMap, err := Load(pMap)
	if err != nil {
		t.Fatalf("Load map quota_probe: %v", err)
	}
	if cMap.Capacity.QuotaProbe.P115 || !cMap.Capacity.QuotaProbe.Quark {
		t.Errorf("quota_probe 映射写法 = %+v，期望 p115=false quark=true", cMap.Capacity.QuotaProbe)
	}
	// 只写部分字段 → 缺的按默认值回填。
	p3 := filepath.Join(dir, "partial.yaml")
	if err := os.WriteFile(p3, []byte("capacity:\n  interval: 2m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c3, err := Load(p3)
	if err != nil {
		t.Fatal(err)
	}
	if !c3.Capacity.Enabled || c3.Capacity.Interval != 2*time.Minute || c3.Capacity.QuotaTTL != 30*time.Minute ||
		c3.Capacity.DiskWarnPercent != 80 || c3.Capacity.DiskCriticalPercent != 90 {
		t.Errorf("部分配置回填不对: %+v", c3.Capacity)
	}
}

// TestReportConfigDefaultsAndLoad BR-11：report 段默认 raw 7 天 / 摘要 90 天 / 总量 200MB；
// 未配置保持默认；显式 0/负数表示不清理、不限总量（不被 ApplyDefaults 回填）；
// RetentionDurations 把 <=0 映射为 -1（report.Config 里 0 是「用默认」）。
func TestReportConfigDefaultsAndLoad(t *testing.T) {
	d := Default().Report
	if d.RawRetentionDays != 7 || d.SummaryRetentionDays != 90 || d.MaxTotalBytes != 200<<20 {
		t.Fatalf("Default().Report = %+v，期望 raw=7 summary=90 max=209715200", d)
	}
	if d.MaxTotalBytes != 209715200 {
		t.Fatalf("Default().Report.MaxTotalBytes = %d want 209715200", d.MaxTotalBytes)
	}
	// 默认配置必须通过 Validate。
	if err := Default().Validate(); err != nil {
		t.Fatalf("Default().Validate(): %v", err)
	}
	// 默认 RetentionDurations 映射：7d / 90d / 200MB。
	raw, sum, maxB := d.RetentionDurations()
	if raw != 7*24*time.Hour || sum != 90*24*time.Hour || maxB != 209715200 {
		t.Fatalf("默认 RetentionDurations = %v/%v/%d", raw, sum, maxB)
	}

	dir := t.TempDir()
	// 未配置 report 段 → 保持默认值。
	pUnset := filepath.Join(dir, "unset.yaml")
	if err := os.WriteFile(pUnset, []byte("server:\n  addr: 127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cu, err := Load(pUnset)
	if err != nil {
		t.Fatalf("Load unset: %v", err)
	}
	if cu.Report != d {
		t.Errorf("未配置 report 段时应为默认值: %+v", cu.Report)
	}

	// 显式配置（含 0 表示不清理 / 不限）。
	pZero := filepath.Join(dir, "zero.yaml")
	if err := os.WriteFile(pZero, []byte("report:\n  raw_retention_days: 0\n  summary_retention_days: -1\n  max_total_bytes: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cz, err := Load(pZero)
	if err != nil {
		t.Fatalf("Load zero: %v", err)
	}
	if cz.Report.RawRetentionDays != 0 || cz.Report.SummaryRetentionDays != -1 || cz.Report.MaxTotalBytes != 0 {
		t.Errorf("显式 0/负数被回填了: %+v", cz.Report)
	}
	zr, zs, zm := cz.Report.RetentionDurations()
	if zr != -1 || zs != -1 || zm != -1 {
		t.Errorf("显式关闭应映射为 -1，得到 %v/%v/%d", zr, zs, zm)
	}

	// 显式覆盖（10 / 30 / 1MB）。
	pCust := filepath.Join(dir, "custom.yaml")
	if err := os.WriteFile(pCust, []byte("report:\n  raw_retention_days: 10\n  summary_retention_days: 30\n  max_total_bytes: 1048576\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cc, err := Load(pCust)
	if err != nil {
		t.Fatalf("Load custom: %v", err)
	}
	if cc.Report.RawRetentionDays != 10 || cc.Report.SummaryRetentionDays != 30 || cc.Report.MaxTotalBytes != 1048576 {
		t.Errorf("覆盖未生效: %+v", cc.Report)
	}
	cr, cs, cm := cc.Report.RetentionDurations()
	if cr != 10*24*time.Hour || cs != 30*24*time.Hour || cm != 1048576 {
		t.Errorf("RetentionDurations 覆盖映射不对: %v/%v/%d", cr, cs, cm)
	}
}

// TestReportValidate：两层都启用时 raw 保留天数不得大于摘要层；任一层不清理（<=0）时不约束。
func TestReportValidate(t *testing.T) {
	c := Default()
	c.Report.RawRetentionDays = 30
	c.Report.SummaryRetentionDays = 7
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "report.raw_retention_days") {
		t.Errorf("want report.raw_retention_days error, got %v", err)
	}
	// 任一层 <=0（不清理）→ 不做对比约束。
	c2 := Default()
	c2.Report.SummaryRetentionDays = 0
	if err := c2.Validate(); err != nil {
		t.Errorf("摘要层不清理时不应报错: %v", err)
	}
	// raw 与摘要相等允许。
	c3 := Default()
	c3.Report.RawRetentionDays = 30
	c3.Report.SummaryRetentionDays = 30
	if err := c3.Validate(); err != nil {
		t.Errorf("raw == summary 应允许: %v", err)
	}
}
