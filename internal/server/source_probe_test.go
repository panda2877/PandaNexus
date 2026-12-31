package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"pandanexus/internal/search"
)

type probeFakeSrc struct {
	name  string
	fail  atomic.Bool
	calls atomic.Int32
	hook  func()
}

func (p *probeFakeSrc) Meta() search.SourceMeta {
	return search.SourceMeta{Name: p.name, Kind: "site", Priority: 10, Enabled: true}
}

func (p *probeFakeSrc) Fetch(ctx context.Context, keyword string) ([]search.Item, error) {
	p.calls.Add(1)
	if p.hook != nil {
		p.hook()
	}
	if p.fail.Load() {
		return nil, errors.New("probe unreachable")
	}
	return []search.Item{{Title: "探活资源", PanType: "quark", Quality: "1080p", ShareURL: "https://pan.quark.cn/s/probeok"}}, nil
}

func TestSourceProberAutoDisableAndRevive(t *testing.T) {
	s, st := newTestServer(t)
	s.cfg.Search.SourceProbeIntervalSec = 1800
	s.cfg.Search.SourceReviveIntervalSec = 7200
	s.cfg.Search.AutoDisableAfterHours = 24
	s.cfg.Search.AutoDisableFailCount = 20
	s.cfg.Search.SourceProbeKeyword = "1080p"

	bad := &probeFakeSrc{name: "prober-bad"}
	good := &probeFakeSrc{name: "prober-good"}
	manualOff := &probeFakeSrc{name: "prober-manual-off"}
	s.agg = search.New(st, []search.Source{bad, good, manualOff}, search.Config{PerSourceTimeout: 2 * time.Second, FailThreshold: 3})
	ctx := t.Context()
	_ = manualOff
	// 手动停用 manualOff（auto_disabled 应为 0）
	if err := s.agg.SetSourceEnabled(ctx, "prober-manual-off", false); err != nil {
		t.Fatal(err)
	}
	// 预置 bad 已失败 19 次，本轮探测再失败 1 次达到 20 -> 自动停用
	if _, err := st.RecordSourceCall(ctx, "prober-bad", false, 0, "seed", 3, 3); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 19; i++ {
		if _, err := st.RecordSourceCall(ctx, "prober-bad", false, 0, "seed", 3, 3); err != nil {
			t.Fatal(err)
		}
	}
	bad.fail.Store(true)
	_ = bad

	p := newSourceProber(s)
	res1 := p.RunRound(ctx)
	if len(res1.AutoDisabled) != 1 || res1.AutoDisabled[0] != "prober-bad" {
		t.Fatalf("round1 auto disabled = %v", res1.AutoDisabled)
	}
	row, _ := st.GetSource(ctx, "prober-bad")
	if row.Enabled || !row.AutoDisabled {
		t.Fatalf("prober-bad should be enabled=false auto_disabled=1: %+v", row)
	}
	// 确认内存运行期同步生效：搜索时该源状态为 skipped
	sr, err := s.agg.SearchQuery(ctx, search.Query{Keyword: "坑王驾到", Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	foundSkipped := false
	for _, so := range sr.Sources {
		if so.Source == "prober-bad" && so.Status == "skipped" {
			foundSkipped = true
		}
	}
	if !foundSkipped {
		t.Fatalf("auto-disabled source still fetched by SearchQuery: %+v", sr.Sources)
	}
	if res1.ProbedRevive != 0 {
		t.Fatalf("manually disabled source should NOT be revival-probed: %+v", res1)
	}

	// bad 保持失败：下一轮只对该源做复活探测（受间隔限制仅 1 次），且继续失败后仍保持自动停用
	res2 := p.RunRound(ctx)
	if res2.ProbedRevive != 1 || len(res2.AutoRevived) != 0 {
		t.Fatalf("revive probe on failing source wrong: %+v", res2)
	}
	// 立即再跑一轮：受 2 小时复活间隔限制，不再重复复活探测
	res3 := p.RunRound(ctx)
	if res3.ProbedRevive != 0 {
		t.Fatalf("revive interval not respected: %+v", res3)
	}

	// 用户手动停用 prober-bad -> auto_disabled 清零
	if err := s.agg.SetSourceEnabled(ctx, "prober-bad", false); err != nil {
		t.Fatal(err)
	}
	bad.fail.Store(false) // bad 恢复可达，但因为是手动停用，后台不应擅自启用
	res4 := newSourceProber(s).RunRound(ctx)
	if len(res4.AutoRevived) != 0 {
		t.Fatalf("user manually disabled source got auto-enabled: %+v", res4)
	}
	row, _ = st.GetSource(ctx, "prober-bad")
	if row.Enabled || row.AutoDisabled {
		t.Fatalf("manual disable state not respected: %+v", row)
	}

	// 正常自动停用 -> 恢复探测成功自动启用（间隔时间清零模拟 2 小时已过）
	if err := s.agg.AutoDisableSource(ctx, "prober-bad"); err != nil {
		t.Fatal(err)
	}
	p4 := newSourceProber(s)
	p4.lastRevive["prober-bad"] = time.Now().Add(-3 * time.Hour)
	res5 := p4.RunRound(ctx)
	if len(res5.AutoRevived) != 1 || res5.AutoRevived[0] != "prober-bad" {
		t.Fatalf("expected auto revive for recovered source: %+v", res5)
	}
	row, _ = st.GetSource(ctx, "prober-bad")
	if !row.Enabled || row.AutoDisabled {
		t.Fatalf("revived source should be enabled and auto_disabled=0: %+v", row)
	}
}
