package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/health"
	"pandanexus/internal/server"
	"pandanexus/internal/store"
)

// verifyBR7Cross 覆盖 BR-7.4 #5：115 / 夸克链路内外矛盾交叉验证（离线断言）。
func verifyBR7Cross(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-7 网盘链路内外交叉验证（BR-7.4）")

	// 隔离库：避免依赖前面 BR 流程遗留的告警 / 凭据 / 冷却状态。
	tmp, err := os.MkdirTemp("", "pandanexus-verify-cross-*")
	if err != nil {
		v.check("BR-7", "交叉验证隔离库创建", false, err.Error())
		return
	}
	defer os.RemoveAll(tmp)
	crossSt, err := store.Open(filepath.Join(tmp, "cross.db"))
	if err != nil {
		v.check("BR-7", "交叉验证隔离库打开", false, err.Error())
		return
	}
	defer crossSt.Close()
	if err := crossSt.Migrate(ctx); err != nil {
		v.check("BR-7", "交叉验证隔离库迁移", false, err.Error())
		return
	}
	cfg := config.Default()
	cfg.Search.Sources = nil
	cfg.Data.Dir = tmp
	cfg.Media.Root = filepath.Join(tmp, "media")
	srv := server.New(cfg, crossSt, "verify")

	// 1) 两个交叉验证探测项已注册为 kind=deep 且绑定固定去重键。
	specByName := map[string]health.ProbeSpec{}
	for _, sp := range srv.HealthLoop().Specs() {
		specByName[sp.Name] = sp
	}
	sp115, ok115 := specByName["cross_validate_netdisk_115"]
	spQ, okQ := specByName["cross_validate_quark"]
	v.check("BR-7", "115/夸克交叉验证探测项注册为深探测并绑定固定去重键",
		ok115 && okQ &&
			sp115.Kind == health.KindDeep && sp115.AlertKey == "cross_validate:netdisk_115" &&
			spQ.Kind == health.KindDeep && spQ.AlertKey == "cross_validate:quark",
		fmt.Sprintf("p115=%q/%q quark=%q/%q", sp115.Kind, sp115.AlertKey, spQ.Kind, spQ.AlertKey))
	if !ok115 || !okQ {
		return
	}

	mgr := health.NewManager(crossSt, nil)
	loop := health.NewProbeLoop(mgr, []health.ProbeSpec{sp115, spQ}, health.LoopConfig{})

	// 2) 缺凭据（外部 no_signal）→ 既不判矛盾也不告警。
	srv.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultNoSignal, Detail: "未绑定 115 凭据"})
	srv.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"})
	res := loop.RunOnce(ctx)
	_, err115 := crossSt.GetAlertState(ctx, "cross_validate:netdisk_115")
	_, errQ := crossSt.GetAlertState(ctx, "cross_validate:quark")
	noSignalOK := len(res) == 2 &&
		res[0].Result == health.ResultNoSignal && res[1].Result == health.ResultNoSignal &&
		err115 != nil && errQ != nil
	v.check("BR-7", "交叉验证缺凭据（no_signal）不判矛盾也不告警", noSignalOK,
		fmt.Sprintf("results=%d alert115_err=%v alertQ_err=%v", len(res), err115, errQ))

	// 3) 矛盾（外部失败 × 内部声称正常）→ 连续 2 次失败（V-5e 防抖默认阈值 2）后 Raise 到固定去重键。
	srv.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultFailed, Detail: "115 Cookie 无效"})
	srv.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultFailed, Detail: "HTTP 401"})
	res = loop.RunOnce(ctx)
	_, e115First := crossSt.GetAlertState(ctx, "cross_validate:netdisk_115")
	_, eQFirst := crossSt.GetAlertState(ctx, "cross_validate:quark")
	v.check("BR-7", "交叉验证首次失败不告警（V-5e 连续失败阈值 2）",
		len(res) == 2 && e115First != nil && eQFirst != nil,
		fmt.Sprintf("results=%d alert115_err=%v alertQ_err=%v", len(res), e115First, eQFirst))
	res = loop.RunOnce(ctx)
	a115, e115 := crossSt.GetAlertState(ctx, "cross_validate:netdisk_115")
	aQ, eQ := crossSt.GetAlertState(ctx, "cross_validate:quark")
	conflictOK := len(res) == 2 &&
		res[0].Result == health.ResultFailed && strings.Contains(res[0].Detail, "内部任务正常但外部探测失败") &&
		res[1].Result == health.ResultFailed && strings.Contains(res[1].Detail, "内部任务正常但外部探测失败") &&
		e115 == nil && a115.State == "open" && eQ == nil && aQ.State == "open"
	v.check("BR-7", "交叉验证矛盾时 Raise 到 cross_validate:netdisk_115 / cross_validate:quark", conflictOK,
		fmt.Sprintf("p115=%s(%s) quark=%s", res[0].Result, a115.State, res[1].Result))

	// 4) 一致（外部正常 × 内部正常）→ Resolve。
	if err := crossSt.PutCredential(ctx, "p115", "cipher", "nonce"); err != nil {
		t := err.Error()
		v.check("BR-7", "交叉验证写入内部凭据状态", false, t)
		return
	}
	_ = crossSt.SetCredentialStatus(ctx, "p115", "ok")
	if err := crossSt.PutCredential(ctx, "quark", "cipher", "nonce"); err != nil {
		v.check("BR-7", "交叉验证写入内部凭据状态", false, err.Error())
		return
	}
	_ = crossSt.SetCredentialStatus(ctx, "quark", "ok")
	srv.SeedProbeSnapshot("p115", health.ProbeResult{Target: "p115", Result: health.ResultOK, Detail: "115 Cookie 有效"})
	srv.SeedProbeSnapshot("quark", health.ProbeResult{Target: "quark", Result: health.ResultOK, Detail: "夸克接口可用"})
	res = loop.RunOnce(ctx)
	a115, e115 = crossSt.GetAlertState(ctx, "cross_validate:netdisk_115")
	aQ, eQ = crossSt.GetAlertState(ctx, "cross_validate:quark")
	consistentOK := len(res) == 2 &&
		res[0].Result == health.ResultOK && res[1].Result == health.ResultOK &&
		e115 == nil && a115.State == "resolved" && eQ == nil && aQ.State == "resolved"
	v.check("BR-7", "交叉验证一致时探测 ok 并 Resolve 去重键告警", consistentOK,
		fmt.Sprintf("p115=%s(%s) quark=%s(%s)", res[0].Result, a115.State, res[1].Result, aQ.State))

	// 5) 反向矛盾（外部正常 × 内部异常）：账号风控冷却未过期 → 连续 2 次失败后判矛盾并 Raise。
	if err := crossSt.SetAccountCooldown(ctx, "p115", 1, time.Now().Add(time.Hour)); err != nil {
		v.check("BR-7", "交叉验证写入 115 风控冷却", false, err.Error())
		return
	}
	res = loop.RunOnce(ctx)
	res = loop.RunOnce(ctx)
	a115, e115 = crossSt.GetAlertState(ctx, "cross_validate:netdisk_115")
	reverseOK := len(res) == 2 &&
		res[0].Result == health.ResultFailed && strings.Contains(res[0].Detail, "内部任务异常但外部探测正常") &&
		res[1].Result == health.ResultOK &&
		e115 == nil && a115.State == "open"
	v.check("BR-7", "交叉验证反向矛盾（外部正常 × 内部冷却/凭据异常）判矛盾并 Raise", reverseOK,
		fmt.Sprintf("p115=%s(%s) quark=%s", res[0].Result, a115.State, res[1].Result))
	_ = crossSt.ClearAccountCooldown(ctx, "p115")

	// 6) 内部权威口径与判矛盾纯函数（导出辅助，供断言/复用）。
	internalOK, internalDetail, available := server.NetdiskInternalState(ctx, crossSt, "p115")
	jFailed := server.JudgeNetdiskCrossValidate(
		health.ProbeResult{Result: health.ResultFailed, Detail: "x"}, time.Now(), true, true, "内部正常", true, "115")
	jNoSnap := server.JudgeNetdiskCrossValidate(
		health.ProbeResult{Result: health.ResultOK, Detail: "x"}, time.Now(), false, true, "内部正常", true, "115")
	jNoSignal := server.JudgeNetdiskCrossValidate(
		health.ProbeResult{Result: health.ResultNoSignal, Detail: "未绑定"}, time.Now(), true, true, "内部正常", true, "115")
	jNoInternal := server.JudgeNetdiskCrossValidate(
		health.ProbeResult{Result: health.ResultOK, Detail: "x"}, time.Now(), true, true, "内部正常", false, "115")
	v.check("BR-7", "内部权威口径与判矛盾纯函数（矛盾 failed / 无快照无信号 / 无内部无信号）",
		available && internalOK &&
			jFailed.Result == health.ResultFailed &&
			jNoSnap.Result == health.ResultNoSignal &&
			jNoSignal.Result == health.ResultNoSignal &&
			jNoInternal.Result == health.ResultNoSignal,
		fmt.Sprintf("internal=%v(%s) judge=%s/%s/%s/%s", internalOK, internalDetail,
			jFailed.Result, jNoSnap.Result, jNoSignal.Result, jNoInternal.Result))
}
