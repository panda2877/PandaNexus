package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"pandanexus/internal/search"
)

func TestSearchPageHitFirstFoldAndPasteModal(t *testing.T) {
	s, st := newTestServer(t)
	// 高优先级空源 + 高优先级失败源 + 低优先级有货源：有货源必须渲染在最前
	injectFakes(s, st,
		&fakeSearchSource{meta: search.SourceMeta{Name: "zz_hit", Kind: "site", Priority: 5, Tags: "pan", Enabled: true}, items: sampleItems()[:1]},
		&fakeSearchSource{meta: search.SourceMeta{Name: "aa_empty", Kind: "site", Priority: 50, Tags: "pan", Enabled: true}},
		&fakeSearchSource{meta: search.SourceMeta{Name: "bb_fault", Kind: "site", Priority: 40, Tags: "anime", Enabled: true}, err: errors.New("upstream timeout")},
	)
	do := loginDo(t, s)

	body := do(http.MethodGet, "/search?q=折叠测试&scope=pan", "", "").Body.String()
	// scope=pan 排除了动漫源 bb_fault，且 bb_fault 不应出现在结果 HTML 中
	if strings.Contains(body, "bb_fault") {
		t.Errorf("scope=pan should exclude anime source bb_fault")
	}
	if !strings.Contains(body, `value="pan" selected`) {
		t.Errorf("scope select should keep pan selected")
	}
	// 只挂有货/空源的场景，验证空组折叠与有货在前
	injectFakes(s, st,
		&fakeSearchSource{meta: search.SourceMeta{Name: "zz_hit2", Kind: "site", Priority: 5, Tags: "pan", Enabled: true}, items: sampleItems()[:1]},
		&fakeSearchSource{meta: search.SourceMeta{Name: "aa_empty2", Kind: "site", Priority: 50, Tags: "pan", Enabled: true}},
		&fakeSearchSource{meta: search.SourceMeta{Name: "bb_fault2", Kind: "site", Priority: 40, Tags: "pan", Enabled: true}, err: errors.New("upstream 503")},
	)
	body = do(http.MethodGet, "/search?q=排序测试", "", "").Body.String()
	hitIdx := strings.Index(body, `id="src-zz_hit2"`)
	emptyIdx := strings.Index(body, `<details class="panel fold-panel">`)
	faultIdx := strings.Index(body, `<details class="panel fault-panel">`)
	if hitIdx < 0 || emptyIdx < 0 || faultIdx < 0 || !(hitIdx < emptyIdx && hitIdx < faultIdx) {
		t.Fatalf("layout order wrong: hit=%d empty=%d fault=%d", hitIdx, emptyIdx, faultIdx)
	}
	if !strings.Contains(body, "upstream 503") {
		t.Errorf("fault detail must still contain original error text")
	}
	// 结果筛选属性必须落在真实行上
	for _, want := range []string{`data-rrow`, `data-result-filter`, `data-hit-group`, `id="search-busy-box"`, `data-busy-panel="#search-busy-box"`, `data-title="星际穿越 4K 国英双语"`} {
		if !strings.Contains(body, want) {
			t.Errorf("filter markup missing %q", want)
		}
	}
	// 弹窗存在且默认不展开
	if !strings.Contains(body, `<dialog id="paste-modal" class="modal" aria-labelledby="paste-modal-title">`) {
		t.Errorf("paste modal should exist and be closed by default")
	}
	if !strings.Contains(body, `data-open-modal="paste-modal"`) {
		t.Errorf("paste modal trigger button missing")
	}

	// POST /search/paste 提交非法文本后浮窗自动 open 并展示拒绝原因
	rec := do(http.MethodPost, "/search/paste", "raw="+url.QueryEscape("不是链接"), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("paste code=%d", rec.Code)
	}
	pbody := rec.Body.String()
	if !strings.Contains(pbody, `<dialog id="paste-modal" class="modal" open`) {
		t.Errorf("paste result should auto-open modal")
	}
	for _, want := range []string{"已拒绝", "无法识别该链接"} {
		if !strings.Contains(pbody, want) {
			t.Errorf("paste modal missing %q", want)
		}
	}
}

func TestSearchPageCompactPreviewTen(t *testing.T) {
	s, st := newTestServer(t)
	var items []search.Item
	for i := 0; i < 12; i++ {
		items = append(items, search.Item{Title: "批量片源 " + strconv.Itoa(i+1), PanType: "quark", Quality: "1080p", ShareURL: "https://pan.quark.cn/s/p" + strconv.Itoa(i)})
	}
	injectFakes(s, st, &fakeSearchSource{meta: search.SourceMeta{Name: "manypan", Kind: "site", Priority: 10, Tags: "pan", Enabled: true}, items: items})
	do := loginDo(t, s)
	body := do(http.MethodGet, "/search?q=批量片源", "", "").Body.String()
	if n := strings.Count(body, `data-extra="1" hidden`); n != 2 {
		t.Errorf("expected 2 hidden preview rows for 12 items, got %d", n)
	}
	if !strings.Contains(body, `data-expand-more`) || !strings.Contains(body, `data-f="exact"`) {
		t.Errorf("expand button or exact-match checkbox missing")
	}
}
