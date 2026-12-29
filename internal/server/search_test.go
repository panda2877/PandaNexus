package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"pandanexus/internal/search"
	"pandanexus/internal/store"
)

// fakeSearchSource 是测试用 Source 适配器（不依赖 search.BuildSources 的合并实现）。
type fakeSearchSource struct {
	meta  search.SourceMeta
	items []search.Item
	err   error
}

func (f *fakeSearchSource) Meta() search.SourceMeta { return f.meta }
func (f *fakeSearchSource) Fetch(_ context.Context, _ string) ([]search.Item, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([]search.Item, len(f.items))
	copy(out, f.items)
	return out, nil
}

// injectFakes 用 fake 来源重建 s.agg（SearchQuery 会用 fake 与临时 sqlite 落检索历史）。
func injectFakes(s *Server, st *store.Store, fakes ...search.Source) {
	srcs := make([]search.Source, 0, len(fakes))
	srcs = append(srcs, fakes...)
	s.agg = search.New(st, srcs, search.Config{})
}

// loginDo 与 login 相同，但支持带 body / header。
func loginDo(t *testing.T, s *Server) func(method, path, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	_ = s.auth.CreateAccount(t.Context(), "tester", "password123")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login code=%d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	return func(method, path, body, contentType string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", contentType)
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.AddCookie(cookie)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr
	}
}

func sampleItems() []search.Item {
	return []search.Item{
		{
			Title: "星际穿越 4K 国英双语", ShareURL: "https://115.com/s/abc", PanType: "115",
			Quality: "4K", Size: "18GB", PublishedAt: "2026-01-02", ExtractCode: "x7y8",
			InLibrary: true, InLibraryLevel: "title", InLibraryNote: "媒体库已有同片名",
		},
		{
			Title: "三体 全集 1080p 磁力", ShareURL: "magnet:?xt=urn:btih:deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", PanType: "magnet",
			InfoHash: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			Quality:  "1080p", Size: "12GB",
		},
		{
			Title: "某剧 百度网盘", ShareURL: "https://pan.baidu.com/s/1xyz", PanType: "baidu",
			Landing: search.LandingTransfer, Quality: "720p", ExtractCode: "8848",
		},
	}
}

func TestAPISearchEmptyKeyword400(t *testing.T) {
	s, st := newTestServer(t)
	injectFakes(s, st, &fakeSearchSource{meta: search.SourceMeta{Name: "ok", Enabled: true}})
	do := loginDo(t, s)
	for _, body := range []string{`{"keyword":""}`, `{"keyword":"   "}`, `{}`} {
		rec := do(http.MethodPost, "/api/v1/search", body, "application/json")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s code=%d want 400", body, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "请输入片名或关键词") {
			t.Errorf("body=%s resp=%s", body, rec.Body.String())
		}
	}
	// 未登录不可访问
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/search", strings.NewReader(`{"keyword":"x"}`))
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated code=%d want 401", rec.Code)
	}
}

func TestAPISearchGroupedResponse(t *testing.T) {
	s, st := newTestServer(t)
	injectFakes(s, st, &fakeSearchSource{
		meta:  search.SourceMeta{Name: "dmhy", Kind: "dmhy", Priority: 50, Enabled: true},
		items: sampleItems(),
	})
	do := loginDo(t, s)
	rec := do(http.MethodPost, "/api/v1/search", `{"keyword":"星际穿越","type":"movie","year":"2014"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp search.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Keyword != "星际穿越" || resp.Type != "movie" || resp.Year != "2014" {
		t.Errorf("resp meta=%+v", resp)
	}
	if len(resp.Sources) != 1 || resp.Sources[0].Source != "dmhy" || resp.Sources[0].Status != "ok" {
		t.Fatalf("sources=%+v", resp.Sources)
	}
	if len(resp.Sources[0].Items) != 3 {
		t.Fatalf("items=%d", len(resp.Sources[0].Items))
	}
	if !resp.Sources[0].Items[0].InLibrary {
		t.Errorf("first item should be in library")
	}
	raw := rec.Body.String()
	for _, key := range []string{`"sources"`, `"status"`, `"health"`, `"fail_count"`, `"items"`, `"cached"`, `"elapsed_ms"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("response missing key %s: %s", key, raw)
		}
	}
}

func TestSearchPageGroupedRenderingAndButtons(t *testing.T) {
	s, st := newTestServer(t)
	injectFakes(s, st, &fakeSearchSource{
		meta:  search.SourceMeta{Name: "dmhy", Kind: "dmhy", Priority: 50, Enabled: true},
		items: sampleItems(),
	})
	do := loginDo(t, s)
	rec := do(http.MethodGet, "/search?q="+url.QueryEscape("三体")+"&type=anime&year=2024", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	must := []string{
		"dmhy", "成功", "3 条",
		"星际穿越 4K 国英双语", "4K", "18GB", "2026-01-02", "x7y8",
		"已在库", "媒体库已有同片名",
		"转存", "离线到 115", "复制链接", "8848",
		"标签" + "不存在", // placeholder replaced below
	}
	must = must[:len(must)-1]
	for _, m := range must {
		if !strings.Contains(body, m) {
			t.Errorf("search page missing %q", m)
		}
	}
	// 百度条目仅展示，不出现离线按钮（离线按钮只来自磁力条目）
	if strings.Count(body, "离线到 115") != 1 {
		t.Errorf("offline button count=%d want 1", strings.Count(body, "离线到 115"))
	}
	if !strings.Contains(body, "/search/paste") {
		t.Errorf("missing paste entry")
	}
	// 导航入口
	for _, nav := range []string{`href="/sources"`, `href="/history"`} {
		if !strings.Contains(body, nav) {
			t.Errorf("nav missing %s", nav)
		}
	}
}

func TestSearchPageEmptyAndFailureCopy(t *testing.T) {
	s, st := newTestServer(t)
	do := loginDo(t, s)

	// 1) 全部成功但 0 条
	injectFakes(s, st, &fakeSearchSource{
		meta: search.SourceMeta{Name: "emptyok", Kind: "site", Enabled: true},
	})
	body := do(http.MethodGet, "/search?q=不存在", "", "").Body.String()
	if !strings.Contains(body, "未找到相关资源") {
		t.Errorf("empty ok page missing 未找到相关资源")
	}
	if !strings.Contains(body, "手动粘贴链接") {
		t.Errorf("empty ok page missing paste hint")
	}

	// 2) 部分成功（空）+ 部分失败：两句话都必须在
	_ = st.UpsertSource(t.Context(), store.Source{Name: "badsrc", Kind: "site", Enabled: true, Status: "failed", FailCount: 3, LastError: "upstream 503"})
	injectFakes(s, st,
		&fakeSearchSource{meta: search.SourceMeta{Name: "emptyok", Kind: "site", Priority: 10, Enabled: true}},
		&fakeSearchSource{meta: search.SourceMeta{Name: "badsrc", Kind: "site", Priority: 5, Enabled: true}, err: errors.New("upstream 503")},
	)
	body = do(http.MethodGet, "/search?q=部分失败", "", "").Body.String()
	for _, m := range []string{"未找到相关资源", "不可用，结果不完整", "upstream 503"} {
		if !strings.Contains(body, m) {
			t.Errorf("partial-fail page missing %q", m)
		}
	}

	// 3) 全部失败
	injectFakes(s, st, &fakeSearchSource{
		meta: search.SourceMeta{Name: "allfailsrc", Kind: "site", Enabled: true},
		err:  errors.New("dial tcp: timeout"),
	})
	body = do(http.MethodGet, "/search?q=全部失败", "", "").Body.String()
	if !strings.Contains(body, "个来源均不可用") || !strings.Contains(body, "dial tcp: timeout") {
		t.Errorf("all-fail page missing copy")
	}

	// 4) 全部停用
	injectFakes(s, st, &fakeSearchSource{
		meta: search.SourceMeta{Name: "disabledsrc", Kind: "site", Enabled: false},
	})
	body = do(http.MethodGet, "/search?q=停用", "", "").Body.String()
	if !strings.Contains(body, "当前没有启用的检索来源") {
		t.Errorf("all-disabled page missing copy")
	}

	// 5) 空白关键词提示
	body = do(http.MethodGet, "/search?q=%20%20", "", "").Body.String()
	if !strings.Contains(body, "请输入片名或关键词") {
		t.Errorf("blank keyword search page missing prompt")
	}
}

// TestSearchPageInputHintOriginalName 断言检索输入框提示用户「可输入中文片名或外文原名」
// （BR-1 §1.1 口径：用户手输外文原名，不做自动翻译/别名表，关键词直传来源）。
func TestSearchPageInputHintOriginalName(t *testing.T) {
	s, _ := newTestServer(t)
	do := loginDo(t, s)
	body := do(http.MethodGet, "/search", "", "").Body.String()
	if !strings.Contains(body, "可输入中文片名或外文原名") {
		t.Errorf("search page input missing 外文原名 hint")
	}
}

func TestSourcesAPIAndToggle(t *testing.T) {
	s, st := newTestServer(t)
	do := loginDo(t, s)
	_ = st.UpsertSource(t.Context(), store.Source{
		Name: "dmhy", Kind: "dmhy", Tags: "anime,bt,magnet,torrent", Enabled: true, Status: "ok",
		LastOKAt: "2026-01-02T03:04:05Z",
	})
	_ = st.UpsertSource(t.Context(), store.Source{
		Name: "quarksite", Kind: "tg-channel", Tags: "quark,baidu", Enabled: false, Status: "failed",
		FailCount: 3, LastError: "403 forbidden",
	})
	injectFakes(s, st)

	rec := do(http.MethodGet, "/api/v1/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []sourceView `json:"items"`
		Count int          `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 2 {
		t.Fatalf("count=%d body=%s", list.Count, rec.Body.String())
	}
	var parsed map[string]map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	for _, it := range list.Items {
		if it.Name == "dmhy" {
			if !it.Enabled || it.Health != "ok" || it.LastOKAt == "" || len(it.SupportedChannels) == 0 {
				t.Errorf("dmhy view=%+v", it)
			}
		}
		if it.Name == "quarksite" {
			// 停用优先于健康状态展示（需求 §3.2），但失败计数与最后错误仍保留。
			if it.Enabled || it.Health != "disabled" || it.Status != "disabled" || it.FailCount != 3 || it.LastError != "403 forbidden" {
				t.Errorf("quarksite view=%+v", it)
			}
			if !strings.Contains(strings.Join(it.SupportedChannels, ","), "夸克") {
				t.Errorf("quarksite channels=%v", it.SupportedChannels)
			}
		}
	}
	// 必须包含所有契约字段
	raw := rec.Body.String()
	for _, key := range []string{`"name"`, `"kind"`, `"supported_channels"`, `"enabled"`, `"health"`, `"fail_count"`, `"last_ok_at"`, `"last_error"`, `"last_checked_at"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("sources api missing %s", key)
		}
	}

	// 停用
	rec = do(http.MethodPost, "/api/v1/sources/dmhy/disable", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("disable code=%d body=%s", rec.Code, rec.Body.String())
	}
	row, err := st.GetSource(t.Context(), "dmhy")
	if err != nil || row.Enabled {
		t.Errorf("after disable row=%+v err=%v", row, err)
	}
	// 启用
	rec = do(http.MethodPost, "/api/v1/sources/dmhy/enable", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("enable code=%d", rec.Code)
	}
	row, _ = st.GetSource(t.Context(), "dmhy")
	if !row.Enabled {
		t.Errorf("after enable row=%+v", row)
	}
	// 未知来源 404
	rec = do(http.MethodPost, "/api/v1/sources/nope/disable", "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown disable code=%d want 404", rec.Code)
	}
}

func TestSourcesPageAndFormActions(t *testing.T) {
	s, st := newTestServer(t)
	do := loginDo(t, s)
	_ = st.UpsertSource(t.Context(), store.Source{Name: "dmhy", Kind: "dmhy", Tags: "magnet,torrent", Enabled: true, Status: "ok"})
	_ = st.UpsertSource(t.Context(), store.Source{Name: "broken", Kind: "site", Enabled: true, Status: "failed", FailCount: 3, LastError: "timeout"})
	injectFakes(s, st)

	body := do(http.MethodGet, "/sources", "", "").Body.String()
	for _, m := range []string{"dmhy", "broken", "已失效", "timeout", "停用", "检查", "磁力", "种子"} {
		if !strings.Contains(body, m) {
			t.Errorf("sources page missing %q", m)
		}
	}

	// 表单停用 → 303，DB 生效；再访问页面显示「停用」与「启用」按钮
	rec := do(http.MethodPost, "/sources/toggle", "name=dmhy&enabled=false", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("toggle code=%d", rec.Code)
	}
	row, _ := st.GetSource(t.Context(), "dmhy")
	if row.Enabled {
		t.Errorf("toggle did not disable dmhy")
	}
	loc := rec.Header().Get("Location")
	body = do(http.MethodGet, loc, "", "").Body.String()
	if !strings.Contains(body, "已停用来源 dmhy") {
		t.Errorf("sources page after toggle missing msg: loc=%q", loc)
	}
	if !strings.Contains(body, ">启用<") {
		t.Errorf("sources page after toggle missing enable button")
	}
	// 再启用
	rec = do(http.MethodPost, "/sources/toggle", "name=dmhy&enabled=true", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("toggle enable code=%d", rec.Code)
	}
	row, _ = st.GetSource(t.Context(), "dmhy")
	if !row.Enabled {
		t.Errorf("toggle did not enable dmhy")
	}

	// 手动检查：CheckSource 合并前是桩（返回 not implemented），路由必须响应并重定向回来源页。
	rec = do(http.MethodPost, "/sources/check", "name=dmhy", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("check code=%d want 303", rec.Code)
	}
	checkLoc := rec.Header().Get("Location")
	if !strings.HasPrefix(checkLoc, "/sources") {
		t.Errorf("check redirect=%q", checkLoc)
	}
}

func TestPasteRejectedAndEmpty(t *testing.T) {
	s, st := newTestServer(t)
	do := loginDo(t, s)
	// ParsePastedLink 在合并前为契约桩（任何输入均返回未实现错误）→ 统一走明确拒绝分支。
	for _, raw := range []string{"", "随便一段无法识别的文本", "https://example.com/not-a-pan"} {
		payload, _ := json.Marshal(map[string]string{"raw": raw})
		rec := do(http.MethodPost, "/api/v1/paste", string(payload), "application/json")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("raw=%q code=%d want 400 body=%s", raw, rec.Code, rec.Body.String())
		}
		var resp pasteResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Action != "rejected" || !strings.Contains(resp.Error, "无法识别该链接") || !strings.Contains(resp.Message, "磁力") {
			t.Errorf("raw=%q resp=%+v", raw, resp)
		}
		if !strings.Contains(rec.Body.String(), "115") || !strings.Contains(rec.Body.String(), "夸克") {
			t.Errorf("reject message should list supported forms: %s", rec.Body.String())
		}
	}
	// 页面上也显示明确拒绝文案
	rec := do(http.MethodPost, "/search/paste", "raw="+url.QueryEscape("不是链接"), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("paste page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "已拒绝") || !strings.Contains(body, "无法识别该链接") {
		t.Errorf("paste page missing rejection copy")
	}
	_ = st
}

func TestSearchHistoryAndRerunAddsNewRecord(t *testing.T) {
	s, st := newTestServer(t)
	injectFakes(s, st, &fakeSearchSource{
		meta:  search.SourceMeta{Name: "dmhy", Kind: "dmhy", Enabled: true},
		items: sampleItems()[:1],
	})
	do := loginDo(t, s)
	rec := do(http.MethodPost, "/api/v1/search", `{"keyword":"星际穿越","type":"movie","year":"2014"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("search code=%d body=%s", rec.Code, rec.Body.String())
	}
	var first search.Response
	_ = json.Unmarshal(rec.Body.Bytes(), &first)
	if first.RequestID <= 0 {
		t.Fatalf("expected recorded request id, got %+v", first)
	}

	// 历史列表
	rec = do(http.MethodGet, "/api/v1/search/history?limit=10", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("history code=%d", rec.Code)
	}
	var hist struct {
		Items []searchHistoryItem `json:"items"`
		Count int                 `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &hist); err != nil {
		t.Fatal(err)
	}
	if hist.Count != 1 || hist.Items[0].Keyword != "星际穿越" {
		t.Fatalf("hist=%+v", hist)
	}
	if len(hist.Items[0].Sources) != 1 || hist.Items[0].Sources[0].Source != "dmhy" || hist.Items[0].Sources[0].Status != "ok" || hist.Items[0].Sources[0].Count != 1 {
		t.Errorf("per-source status=%+v", hist.Items[0].Sources)
	}

	// 重跑（路径形式）→ 新增记录，不覆盖旧记录
	rec = do(http.MethodPost, "/api/v1/search/history/"+itoa(first.RequestID)+"/rerun", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("rerun code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 重跑（body 形式）
	rec = do(http.MethodPost, "/api/v1/search/rerun", `{"id":`+itoa(first.RequestID)+`}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("rerun body code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/search/history?limit=10", "", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &hist)
	if hist.Count != 3 {
		t.Fatalf("history count=%d want 3 (rerun must append)", hist.Count)
	}
	ids := map[int64]bool{}
	for _, it := range hist.Items {
		ids[it.ID] = true
	}
	if !ids[first.RequestID] {
		t.Errorf("original record overwritten/lost: %+v", hist.Items)
	}

	// 不存在的记录
	rec = do(http.MethodPost, "/api/v1/search/rerun", `{"id":999999}`, "application/json")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown rerun code=%d want 404", rec.Code)
	}

	// 历史页面：检索历史 + 每源状态 + 重跑按钮 + 入库历史标题
	body := do(http.MethodGet, "/history", "", "").Body.String()
	for _, m := range []string{"检索历史", "星际穿越", "dmhy：ok", "重跑", "入库历史"} {
		if !strings.Contains(body, m) {
			t.Errorf("history page missing %q", m)
		}
	}

	// 历史页重跑按钮：新增记录并重定向回历史页
	rec = do(http.MethodPost, "/search/rerun", "id="+itoa(first.RequestID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("page rerun code=%d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Location"), "/history?rerun=") {
		t.Errorf("page rerun location=%q", rec.Header().Get("Location"))
	}
	rec = do(http.MethodGet, "/api/v1/search/history?limit=10", "", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &hist)
	if hist.Count != 4 {
		t.Errorf("history count=%d want 4 after page rerun", hist.Count)
	}
}

func TestLandingHistoryAPI(t *testing.T) {
	s, st := newTestServer(t)
	do := loginDo(t, s)
	_ = st
	// store landing 方法合并前为桩（返回 nil, nil）→ API 仍应 200 且 shape 稳定。
	rec := do(http.MethodGet, "/api/v1/landing-history?limit=5", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"items"`) || !strings.Contains(rec.Body.String(), `"count"`) {
		t.Errorf("landing history resp=%s", rec.Body.String())
	}
}

func itoa(n int64) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(jsonNumber(n), "\n", ""), " ", ""))
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestAPISearchAlsoInSourcesAndSSRHint(t *testing.T) {
	s, st := newTestServer(t)
	injectFakes(s, st,
		&fakeSearchSource{
			meta: search.SourceMeta{Name: "srcA", Kind: "rss", Priority: 30, Enabled: true},
			items: []search.Item{
				{Title: "共享资源 4K", ShareURL: "https://115.com/s/SAME111", PanType: "115"},
				{Title: "独有资源", ShareURL: "https://115.com/s/UNIQ111", PanType: "115"},
			},
		},
		&fakeSearchSource{
			meta: search.SourceMeta{Name: "srcB", Kind: "rss", Priority: 20, Enabled: true},
			items: []search.Item{
				{Title: "共享资源 另一条", ShareURL: "https://115.com/s/SAME111?password=abcd", PanType: "115"},
			},
		},
	)
	do := loginDo(t, s)
	rec := do(http.MethodPost, "/api/v1/search", `{"keyword":"共享资源"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var apiResp struct {
		Sources []struct {
			Source string        `json:"source"`
			Items  []search.Item `json:"items"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	bySource := map[string][]search.Item{}
	for _, so := range apiResp.Sources {
		bySource[so.Source] = so.Items
	}
	if got := bySource["srcA"][0].AlsoInSources; len(got) != 1 || got[0] != "srcB" {
		t.Errorf("srcA also_in_sources=%v want [srcB]", got)
	}
	if got := bySource["srcB"][0].AlsoInSources; len(got) != 1 || got[0] != "srcA" {
		t.Errorf("srcB also_in_sources=%v want [srcA]", got)
	}
	if got := bySource["srcA"][1].AlsoInSources; len(got) != 0 {
		t.Errorf("unique item should have no also_in_sources: %v", got)
	}

	rec = do(http.MethodGet, "/search?q="+url.QueryEscape("共享资源"), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "其他来源也有：srcB") {
		t.Errorf("SSR page missing other-sources hint: %s", body)
	}
	if !strings.Contains(body, "其他来源也有：srcA") {
		t.Errorf("SSR page missing reciprocal hint: %s", body)
	}
}
