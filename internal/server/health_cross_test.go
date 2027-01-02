package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func seedCredStatus(t *testing.T, st *store.Store, name, status string) {
	t.Helper()
	ctx := context.Background()
	if err := st.PutCredential(ctx, name, "cipher", "nonce"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCredentialStatus(ctx, name, status); err != nil {
		t.Fatal(err)
	}
}

func TestCrossValidateNetdisk115Probe(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()
	probe := s.crossValidateNetdisk115Probe()

	// 无外部快照 → no_signal。
	if res := probe(ctx); res.Result != health.ResultNoSignal {
		t.Errorf("no snapshot probe=%+v", res)
	}

	// 外部无信号（缺凭据）→ no_signal，不判矛盾。
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultNoSignal, Detail: "未绑定 115 凭据"})
	if res := probe(ctx); res.Result != health.ResultNoSignal {
		t.Errorf("external no_signal probe=%+v", res)
	}

	// 矛盾一：外部失败 × 内部声称正常（凭据 ok、无冷却、无告警）。
	seedCredStatus(t, st, "p115", "ok")
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultFailed, Detail: "115 Cookie 无效"})
	res := probe(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务正常但外部探测失败") {
		t.Errorf("external failed / internal ok probe=%+v", res)
	}

	// 一致（都不可用）：外部失败 × 内部凭据 rate_limited → ok。
	if err := st.SetCredentialStatus(ctx, "p115", "rate_limited"); err != nil {
		t.Fatal(err)
	}
	if res := probe(ctx); res.Result != health.ResultOK {
		t.Errorf("both down probe=%+v", res)
	}

	// 一致（都正常）：外部 ok × 内部正常 → ok。
	seedCredStatus(t, st, "p115", "ok")
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultOK, Detail: "115 Cookie 有效"})
	if res := probe(ctx); res.Result != health.ResultOK {
		t.Errorf("both ok probe=%+v", res)
	}

	// 矛盾二：外部正常 × 内部异常（风控冷却未过期）。
	if err := st.SetAccountCooldown(ctx, "p115", 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	res = probe(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务异常但外部探测正常") {
		t.Errorf("external ok / internal cooldown probe=%+v", res)
	}
	if err := st.ClearAccountCooldown(ctx, "p115"); err != nil {
		t.Fatal(err)
	}

	// 矛盾三：外部正常 × 内部告警 open（netdisk:115_rate_limited）。
	if err := st.UpsertAlertState(ctx, store.AlertState{
		DedupeKey: health.AlertKeyRateLimit115, Level: health.LevelWarning,
		State: "open", Title: "115 触发风控限流", Detail: "x",
		FirstSeenAt: time.Now().UTC().Format(time.RFC3339), UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	res = probe(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务异常但外部探测正常") {
		t.Errorf("external ok / internal alert open probe=%+v", res)
	}

	// 数据库未初始化 → no_signal。
	s.st = nil
	if res := probe(ctx); res.Result != health.ResultNoSignal {
		t.Errorf("nil store probe=%+v", res)
	}
}

func TestCrossValidateQuarkProbe(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()
	probe := s.crossValidateQuarkProbe()

	// 无外部快照 → no_signal。
	if res := probe(ctx); res.Result != health.ResultNoSignal {
		t.Errorf("no snapshot probe=%+v", res)
	}
	// 缺凭据（外部 no_signal）→ no_signal，不判矛盾。
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"})
	if res := probe(ctx); res.Result != health.ResultNoSignal {
		t.Errorf("external no_signal probe=%+v", res)
	}

	// 矛盾：外部失败 × 内部声称正常 → failed。
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultFailed, Detail: "HTTP 401"})
	res := probe(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务正常但外部探测失败") {
		t.Errorf("external failed / internal ok probe=%+v", res)
	}

	// 一致（都不可用）：凭据 auth_invalid → ok。
	seedCredStatus(t, st, "quark", "auth_invalid")
	if res := probe(ctx); res.Result != health.ResultOK {
		t.Errorf("both down probe=%+v", res)
	}

	// 一致（都正常）→ ok。
	seedCredStatus(t, st, "quark", "ok")
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultOK, Detail: "夸克接口可用"})
	if res := probe(ctx); res.Result != health.ResultOK {
		t.Errorf("both ok probe=%+v", res)
	}

	// 矛盾：外部正常 × 内部限流告警 open → failed。
	if err := st.UpsertAlertState(ctx, store.AlertState{
		DedupeKey: "netdisk:quark_rate_limited", Level: health.LevelWarning,
		State: "open", Title: "夸克限流", Detail: "x",
		FirstSeenAt: time.Now().UTC().Format(time.RFC3339), UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	res = probe(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务异常但外部探测正常") {
		t.Errorf("external ok / internal alert open probe=%+v", res)
	}
}

func TestCrossValidateNetdiskLoopRaiseAndResolve(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()

	specByName := map[string]health.ProbeSpec{}
	for _, sp := range s.HealthLoop().Specs() {
		specByName[sp.Name] = sp
	}
	sp115, ok := specByName["cross_validate_netdisk_115"]
	if !ok {
		t.Fatal("missing spec cross_validate_netdisk_115")
	}
	if sp115.Kind != health.KindDeep || sp115.AlertKey != "cross_validate:netdisk_115" {
		t.Fatalf("unexpected spec: %+v", sp115)
	}
	spQuark, ok := specByName["cross_validate_quark"]
	if !ok {
		t.Fatal("missing spec cross_validate_quark")
	}
	if spQuark.Kind != health.KindDeep || spQuark.AlertKey != "cross_validate:quark" {
		t.Fatalf("unexpected spec: %+v", spQuark)
	}

	mgr := health.NewManager(st, nil)
	loop := health.NewProbeLoop(mgr, []health.ProbeSpec{sp115, spQuark}, health.LoopConfig{})

	// 缺凭据（外部 no_signal）→ 既不判矛盾也不告警。
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultNoSignal, Detail: "未绑定 115 凭据"})
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"})
	results := loop.RunOnce(ctx)
	if len(results) != 2 || results[0].Result != health.ResultNoSignal || results[1].Result != health.ResultNoSignal {
		t.Fatalf("no_signal results=%+v", results)
	}
	if _, err := st.GetAlertState(ctx, "cross_validate:netdisk_115"); err == nil {
		t.Error("no_signal should not raise alert cross_validate:netdisk_115")
	}
	if _, err := st.GetAlertState(ctx, "cross_validate:quark"); err == nil {
		t.Error("no_signal should not raise alert cross_validate:quark")
	}

	// 矛盾 → 连续 2 次失败（V-5e 防抖默认阈值 2）后 Raise 到固定去重键。
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultFailed, Detail: "115 Cookie 无效"})
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultFailed, Detail: "HTTP 401"})
	results = loop.RunOnce(ctx)
	if len(results) != 2 || results[0].Result != health.ResultFailed || results[1].Result != health.ResultFailed {
		t.Fatalf("conflict results=%+v", results)
	}
	if _, err := st.GetAlertState(ctx, "cross_validate:netdisk_115"); err == nil {
		t.Error("首次失败不应立即告警（默认阈值 2）")
	}
	results = loop.RunOnce(ctx)
	if len(results) != 2 || results[0].Result != health.ResultFailed || results[1].Result != health.ResultFailed {
		t.Fatalf("conflict results=%+v", results)
	}
	for _, key := range []string{"cross_validate:netdisk_115", "cross_validate:quark"} {
		a, err := st.GetAlertState(ctx, key)
		if err != nil || a.State != "open" {
			t.Errorf("alert %s state=%+v err=%v", key, a, err)
		}
	}

	// 恢复一致（都正常）→ Resolve。
	seedCredStatus(t, st, "p115", "ok")
	seedCredStatus(t, st, "quark", "ok")
	s.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultOK, Detail: "115 Cookie 有效"})
	s.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultOK, Detail: "夸克接口可用"})
	results = loop.RunOnce(ctx)
	if len(results) != 2 || results[0].Result != health.ResultOK || results[1].Result != health.ResultOK {
		t.Fatalf("consistent results=%+v", results)
	}
	for _, key := range []string{"cross_validate:netdisk_115", "cross_validate:quark"} {
		a, err := st.GetAlertState(ctx, key)
		if err != nil || a.State != "resolved" {
			t.Errorf("alert %s state=%+v err=%v", key, a, err)
		}
	}
}
