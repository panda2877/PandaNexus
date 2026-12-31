package search

import (
	"testing"
	"time"
)

func TestScopeFilterPanAndAnime(t *testing.T) {
	an := &fakeSource{meta: SourceMeta{Name: "mikan-x", Kind: "site", Tags: "anime,bt", Enabled: true, Priority: 50},
		items: []Item{{Title: "anime item", ShareURL: "magnet:?xt=1"}}}
	pan := &fakeSource{meta: SourceMeta{Name: "pan-x", Kind: "panhub", Tags: "pan,115", Enabled: true, Priority: 40},
		items: []Item{{Title: "pan item", PanType: "quark", ShareURL: "https://pan.quark.cn/s/abc124"}}}
	agg := New(nil, []Source{an, pan}, Config{PerSourceTimeout: 2 * time.Second})

	// 默认全部来源
	all, err := agg.SearchQuery(t.Context(), Query{Keyword: "片名A"})
	if err != nil || len(all.Sources) != 2 || all.ExcludedByScope != 0 {
		t.Fatalf("scope=all sources=%d excluded=%d err=%v", len(all.Sources), all.ExcludedByScope, err)
	}

	// 仅网盘综合源：跳过动漫源
	panResp, err := agg.SearchQuery(t.Context(), Query{Keyword: "片名B", Scope: "pan"})
	if err != nil || len(panResp.Sources) != 1 || panResp.Sources[0].Source != "pan-x" || panResp.ExcludedByScope != 1 {
		t.Fatalf("scope=pan sources=%+v excluded=%d err=%v", panResp.Sources, panResp.ExcludedByScope, err)
	}

	// 仅动漫源
	anResp, err := agg.SearchQuery(t.Context(), Query{Keyword: "片名C", Scope: "anime"})
	if err != nil || len(anResp.Sources) != 1 || anResp.Sources[0].Source != "mikan-x" || anResp.ExcludedByScope != 1 {
		t.Fatalf("scope=anime sources=%+v excluded=%d err=%v", anResp.Sources, anResp.ExcludedByScope, err)
	}
}

func TestAnimeSourceTimeoutCap(t *testing.T) {
	an := &fakeSource{meta: SourceMeta{Name: "mikan-slow", Kind: "mikan", Tags: "anime", Enabled: true}, sleep: 2 * time.Second}
	pan := &fakeSource{meta: SourceMeta{Name: "pan-ok", Kind: "panhub", Tags: "pan", Enabled: true},
		sleep: 30 * time.Millisecond, items: []Item{{Title: "pan", PanType: "quark", ShareURL: "https://pan.quark.cn/s/abc123"}}}
	agg := New(nil, []Source{an, pan}, Config{PerSourceTimeout: 3 * time.Second, AnimeSourceTimeout: 120 * time.Millisecond})

	start := time.Now()
	resp, err := agg.SearchQuery(t.Context(), Query{Keyword: "片名D"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("anime timeout cap did not shorten wait: %v", elapsed)
	}
	for _, so := range resp.Sources {
		switch so.Source {
		case "mikan-slow":
			if so.Status != "timeout" {
				t.Fatalf("anime source status=%s want timeout", so.Status)
			}
		case "pan-ok":
			if so.Status != "ok" || len(so.Items) != 1 {
				t.Fatalf("pan source status=%s items=%d want ok/1", so.Status, len(so.Items))
			}
		}
	}
}
