package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/search"
)

// testUpstreamAdoptAtom 包含一条可推导来源的 PanHub 新插件提示（ouge2 → ouge 站点适配器）
// 与一条不可推导来源的移除提示（labi）。
const testUpstreamAdoptAtom = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Grit::Commit/cccccccccccccccccccccccccccccccccccccccc</id>
    <title>新增插件 ouge2</title>
    <updated>2026-12-28T00:00:00Z</updated>
  </entry>
  <entry>
    <id>tag:github.com,2008:Grit::Commit/dddddddddddddddddddddddddddddddddddddddd</id>
    <title>移除失效插件 plugin/labi</title>
    <updated>2026-12-27T00:00:00Z</updated>
  </entry>
</feed>`

func newTestUpstreamAdoptServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		_, _ = w.Write([]byte(testUpstreamAdoptAtom))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// newFakeNxogServer 模拟 PanHub ouge 站点（苹果 CMS JSON），供采纳后的来源真实参与检索。
func newFakeNxogServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":1,"msg":"ok","list":[{"vod_id":1,"vod_name":"星际穿越 4K 国配","vod_down_from":"115","vod_down_url":"https://115.com/s/adopt01","vod_pubdate":"2026-01-02"}]}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// setupUpstreamAdoptEnv 创建一个带自定义 atom 源的测试服务，同步后返回两条提示的 id。
func setupUpstreamAdoptEnv(t *testing.T) (s *Server, do func(method, path, body, contentType string) *httptest.ResponseRecorder, addedID, removedID int64) {
	t.Helper()
	s, _ = newTestServer(t)
	feed := newTestUpstreamAdoptServer(t)
	s.cfg.Upstream.Feeds = []config.UpstreamFeed{
		{Repo: "wu529778790/panhub.shenzjd.com", URL: feed.URL},
	}
	do = loginDo(t, s)
	rec := do(http.MethodPost, "/api/v1/upstream/sync", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sync code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/upstream/notices", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list code=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Items []upstreamNoticeItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 2 {
		t.Fatalf("notices=%d want 2", len(listResp.Items))
	}
	for _, it := range listResp.Items {
		switch it.Plugin {
		case "ouge2":
			addedID = it.ID
		case "labi":
			removedID = it.ID
		}
	}
	if addedID == 0 || removedID == 0 {
		t.Fatalf("notices ids not found: %+v", listResp.Items)
	}
	return s, do, addedID, removedID
}

func TestAPIAdoptUpstreamNoticeIdempotentAndSearchable(t *testing.T) {
	s, do, addedID, _ := setupUpstreamAdoptEnv(t)
	nxog := newFakeNxogServer(t)

	// 未登录：新端点与现有 /api/v1/* 一致返回 401。
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/upstream/notices/1/adopt", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated adopt code=%d want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/upstream/adopt", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated batch adopt code=%d want 401", rec.Code)
	}

	// 采纳单条（带 url 覆盖，把来源指向本机假的 ouge 站点）。
	body := `{"url":"` + nxog.URL + `"}`
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+itoa64(addedID)+"/adopt", body, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	var adoptResp struct {
		OK      bool     `json:"ok"`
		Adopted int      `json:"adopted"`
		Skipped int      `json:"skipped"`
		Sources []string `json:"sources"`
		Errors  []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &adoptResp); err != nil {
		t.Fatal(err)
	}
	if !adoptResp.OK || adoptResp.Adopted != 1 || adoptResp.Skipped != 0 || len(adoptResp.Sources) != 1 ||
		adoptResp.Sources[0] != "ouge2" || len(adoptResp.Errors) != 0 {
		t.Fatalf("adopt resp=%+v body=%s", adoptResp, rec.Body.String())
	}

	// 落库：提示标为已采纳，记录派生出的来源名/类型/URL。
	row, err := s.st.GetUpstreamNotice(t.Context(), addedID)
	if err != nil {
		t.Fatal(err)
	}
	if !row.Adopted || row.AdoptedName != "ouge2" || row.AdoptedKind != "ouge" || row.AdoptedURL != nxog.URL || row.AdoptedAt == "" {
		t.Fatalf("notice after adopt=%+v", row)
	}

	// 重复采纳幂等：不重复加来源。
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+itoa64(addedID)+"/adopt", body, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("second adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &adoptResp); err != nil {
		t.Fatal(err)
	}
	if adoptResp.Adopted != 0 || adoptResp.Skipped != 1 || len(adoptResp.Sources) != 0 || len(adoptResp.Errors) != 0 {
		t.Fatalf("idempotent adopt resp=%+v", adoptResp)
	}
	adoptedRows, err := s.st.ListAdoptedUpstreamSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(adoptedRows) != 1 {
		t.Fatalf("adopted sources=%d want 1", len(adoptedRows))
	}

	// 来源清单可见（启用态）。
	rec = do(http.MethodGet, "/api/v1/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources code=%d body=%s", rec.Code, rec.Body.String())
	}
	var srcResp struct {
		Items []sourceView `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &srcResp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range srcResp.Items {
		if it.Name == "ouge2" {
			found = true
			if !it.Enabled {
				t.Errorf("adopted source ouge2 should be enabled: %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("adopted source ouge2 missing from /api/v1/sources: %+v", srcResp.Items)
	}

	// 采纳后立即参与检索：结果里出现 ouge2 来源且抓到条目。
	rec = do(http.MethodPost, "/api/v1/search", `{"keyword":"星际穿越"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("search code=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp search.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatal(err)
	}
	hit := false
	for _, so := range searchResp.Sources {
		if so.Source == "ouge2" {
			hit = true
			if so.Status != "ok" || len(so.Items) == 0 {
				t.Errorf("adopted source outcome=%+v want status=ok with items", so)
			}
		}
	}
	if !hit {
		t.Fatalf("adopted source ouge2 did not participate in search: %+v", searchResp.Sources)
	}
	if searchResp.TotalValid == 0 {
		// API 响应不带 total_valid，按返回条目累加校验。
		total := 0
		for _, so := range searchResp.Sources {
			total += len(so.Items)
		}
		if total == 0 {
			t.Errorf("search returned no items at all: %+v", searchResp)
		}
	}

	// 持久层合并：重启后（新 Server 实例 + 同一库）采纳来源仍在来源清单与聚合器中。
	s2 := New(s.cfg, s.st, "test")
	specs := s2.mergedSearchSpecs(context.Background())
	hasSpec := false
	for _, sp := range specs {
		if sp.Name == "ouge2" && sp.Enabled && sp.Kind == "ouge" && sp.URL == nxog.URL {
			hasSpec = true
		}
	}
	if !hasSpec {
		t.Fatalf("adopted source missing from merged specs after restart: %+v", specs)
	}
	if s2.agg == nil || !s2.agg.Has("ouge2") {
		t.Fatalf("adopted source not registered into aggregator after restart")
	}
}

func TestAPIAdoptUpstreamNoticeErrors(t *testing.T) {
	s, do, addedID, removedID := setupUpstreamAdoptEnv(t)

	// 不存在的提示 → 404。
	rec := do(http.MethodPost, "/api/v1/upstream/notices/99999/adopt", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing notice adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 无效 id → 400。
	rec = do(http.MethodPost, "/api/v1/upstream/notices/abc/adopt", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 不可推导的提示（移除源提示）→ 400 且带原因。
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+itoa64(removedID)+"/adopt", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-derivable adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "不支持采纳") {
		t.Errorf("non-derivable adopt body=%s want 不支持采纳", rec.Body.String())
	}
	// 非法 URL 覆盖 → 400。
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+itoa64(addedID)+"/adopt", `{"url":"ftp://x"}`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad url adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 上述失败均不应把提示标为已采纳。
	row, err := s.st.GetUpstreamNotice(t.Context(), addedID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Adopted || row.AdoptedName != "" {
		t.Fatalf("failed adopt should not mark notice adopted: %+v", row)
	}
	rows, err := s.st.ListAdoptedUpstreamSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("failed adopt should not add adopted source: %+v", rows)
	}
}

func TestAPIAdoptBatch(t *testing.T) {
	s, do, addedID, removedID := setupUpstreamAdoptEnv(t)

	// 批量：可推导的采纳、不可推导的记错误、不存在的记错误，HTTP 仍 200。
	payload := `{"ids":[` + itoa64(addedID) + `,` + itoa64(removedID) + `,99999]}`
	rec := do(http.MethodPost, "/api/v1/upstream/adopt", payload, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("batch adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool     `json:"ok"`
		Adopted int      `json:"adopted"`
		Skipped int      `json:"skipped"`
		Sources []string `json:"sources"`
		Errors  []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Adopted != 1 || resp.Skipped != 0 || len(resp.Sources) != 1 || resp.Sources[0] != "ouge2" || len(resp.Errors) != 2 {
		t.Fatalf("batch adopt resp=%+v body=%s", resp, rec.Body.String())
	}

	// 再次批量：已采纳的计 skipped，不重复加来源。
	rec = do(http.MethodPost, "/api/v1/upstream/adopt", payload, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("batch adopt again code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Adopted != 0 || resp.Skipped != 1 || len(resp.Sources) != 0 || len(resp.Errors) != 2 {
		t.Fatalf("idempotent batch adopt resp=%+v", resp)
	}
	rows, err := s.st.ListAdoptedUpstreamSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("adopted sources=%d want 1", len(rows))
	}

	// 表单形态 ids=1,2 也接受；空 ids → 400。
	rec = do(http.MethodPost, "/api/v1/upstream/adopt", "ids="+itoa64(addedID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("form batch adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Skipped != 1 || resp.Adopted != 0 {
		t.Fatalf("form batch adopt resp=%+v", resp)
	}
	rec = do(http.MethodPost, "/api/v1/upstream/adopt", `{"ids":[]}`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty ids batch adopt code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSourcesPageUpstreamAdoptButton(t *testing.T) {
	_, do, addedID, removedID := setupUpstreamAdoptEnv(t)

	// 同步后：两条提示都有「采纳」按钮。
	rec := do(http.MethodGet, "/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Count(body, `action="/sources/upstream/adopt"`) != 2 {
		t.Fatalf("want 2 adopt forms before adopting, body has %d", strings.Count(body, `action="/sources/upstream/adopt"`))
	}
	if !strings.Contains(body, "采纳") {
		t.Errorf("sources page missing adopt button")
	}

	// SSR form POST 采纳：303 回 /sources 带提示。
	rec = do(http.MethodPost, "/sources/upstream/adopt", "id="+itoa64(addedID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("adopt form code=%d want 303 body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/sources?msg=") {
		t.Errorf("adopt redirect location=%q", loc)
	}

	// 采纳后：该行变「已采纳」并显示新来源名；只剩另一条还有采纳按钮。
	rec = do(http.MethodGet, "/sources", "", "")
	body = rec.Body.String()
	if !strings.Contains(body, "已采纳") || !strings.Contains(body, "<code>ouge2</code>") {
		t.Errorf("sources page missing adopted state/source name")
	}
	if strings.Count(body, `action="/sources/upstream/adopt"`) != 1 {
		t.Errorf("want 1 adopt form after adopting one notice, got %d", strings.Count(body, `action="/sources/upstream/adopt"`))
	}
	if !strings.Contains(body, "ouge2") {
		t.Errorf("sources page missing adopted source name ouge2")
	}

	// 再次采纳同一提示：303 提示已采纳不重复添加，未新增来源。
	rec = do(http.MethodPost, "/sources/upstream/adopt", "id="+itoa64(addedID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("repeat adopt form code=%d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "%E5%B7%B2%E9%87%87%E7%BA%B3") {
		t.Errorf("repeat adopt redirect location=%q", loc)
	}

	// 不可推导的提示（移除源）SSR 采纳 → 303 bad=1。
	rec = do(http.MethodPost, "/sources/upstream/adopt", "id="+itoa64(removedID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("non-derivable adopt form code=%d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/sources?bad=1") {
		t.Errorf("non-derivable adopt redirect location=%q", loc)
	}

	// 无 id → 303 bad=1。
	rec = do(http.MethodPost, "/sources/upstream/adopt", "", "")
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "/sources?bad=1") {
		t.Errorf("no-id adopt code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
