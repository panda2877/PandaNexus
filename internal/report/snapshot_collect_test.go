package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

func TestCollectSnapshotRedactsCredentials(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertExposureItem(ctx, store.ExposureItem{
		Service: "emby", Addr: "127.0.0.1:8096", AuthState: "auth", RiskLevel: "low",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceOrganizeRules(ctx, []store.OrganizeRuleRecord{
		{Seq: 1, Name: "科幻", WhenJSON: `{"genre":"scifi"}`, Target: "电影/科幻", Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertInvariantCheck(ctx, store.InvariantCheck{
		Invariant: "INV-1", API: "/System/Configuration", FieldPath: "x", Value: "false", Verdict: "ok", ReadAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Server.Addr = "127.0.0.1:18080"
	cfg.Proxy.URL = "http://user:pass@127.0.0.1:7890"
	cfg.Proxy.ControllerSecret = "PROXY-CONTROLLER-SECRET"
	cfg.Emby.APIKey = "EMBY-APIKEY-SECRET"
	cfg.TMDB.APIKey = "TMDB-APIKEY-SECRET"
	cfg.Netdisk.P115Cookie = "P115-COOKIE-SECRET"
	cfg.Netdisk.QuarkCookie = "QUARK-COOKIE-SECRET"
	cfg.Notifier.AstrBot.APIKey = "ASTRBOT-APIKEY-SECRET"

	snap := CollectSnapshot(ctx, SnapshotOptions{
		Config: cfg, Store: st, ProxySummary: "节点数=3 策略组数=2 规则数=7",
	})
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, secret := range []string{
		"PROXY-CONTROLLER-SECRET", "EMBY-APIKEY-SECRET", "TMDB-APIKEY-SECRET",
		"P115-COOKIE-SECRET", "QUARK-COOKIE-SECRET", "ASTRBOT-APIKEY-SECRET",
		"user:pass",
	} {
		if strings.Contains(s, secret) {
			t.Errorf("快照泄露凭据 %q: %s", secret, s)
		}
	}
	if snap.Central["data_dir"] != dir || snap.Central["server_addr"] != "127.0.0.1:18080" {
		t.Errorf("central 缺少关键配置: %v", snap.Central)
	}
	if len(snap.Exposures) == 0 || !strings.Contains(snap.Exposures[0], "emby") {
		t.Errorf("暴露面未采集: %v", snap.Exposures)
	}
	if len(snap.Classify) == 0 || !strings.Contains(snap.Classify[0], "科幻") {
		t.Errorf("分类规则未采集: %v", snap.Classify)
	}
	if snap.ProxySummary != "节点数=3 策略组数=2 规则数=7" {
		t.Errorf("proxy_summary=%q", snap.ProxySummary)
	}
	v, ok := snap.EmbySwitches["observed_verdicts"].(map[string]any)
	if !ok || v["INV-1"] != "ok" {
		t.Errorf("emed 观测未采集: %v", snap.EmbySwitches)
	}
}

func TestSaveSnapshotRedactsAndDiff(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, Config{Dir: dir})

	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Search.Sources = nil
	snapA := CollectSnapshot(ctx, SnapshotOptions{Config: cfg, Store: st})
	// 即使调用方塞进带凭据键的 map，SaveSnapshot 也必须在落库前 Redact。
	snapA.Central["p115_cookie"] = "LEAK-SECRET"
	idA, shaA, err := svc.SaveSnapshot(ctx, snapA)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := st.GetConfigSnapshot(ctx, idA)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ca.ContentJSON, "LEAK-SECRET") {
		t.Fatalf("SaveSnapshot 未脱敏: %s", ca.ContentJSON)
	}

	cfg.Server.Addr = "127.0.0.1:19999"
	snapB := CollectSnapshot(ctx, SnapshotOptions{Config: cfg, Store: st})
	idB, shaB, err := svc.SaveSnapshot(ctx, snapB)
	if err != nil {
		t.Fatal(err)
	}
	if shaA == shaB {
		t.Fatalf("配置变更后 SHA 仍相同")
	}
	cb, _ := st.GetConfigSnapshot(ctx, idB)
	diffs, err := DiffSnapshots(ca.ContentJSON, cb.ContentJSON)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) == 0 || !strings.Contains(strings.Join(diffs, "\n"), "server_addr") {
		t.Errorf("差异未体现 server_addr 变更: %v", diffs)
	}
	same, _ := DiffSnapshots(ca.ContentJSON, ca.ContentJSON)
	if len(same) != 0 {
		t.Errorf("同快照自比应无差异: %v", same)
	}
}
