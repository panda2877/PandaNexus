package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/config"
)

const testUpstreamAtom = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Grit::Commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</id>
    <title>新增插件 488run</title>
    <updated>2026-12-28T00:00:00Z</updated>
  </entry>
  <entry>
    <id>tag:github.com,2008:Grit::Commit/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb</id>
    <title>移除失效插件 plugin/labi</title>
    <updated>2026-12-27T00:00:00Z</updated>
  </entry>
</feed>`

func newTestUpstreamServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		_, _ = w.Write([]byte(testUpstreamAtom))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestAPIUpstreamSyncIdempotentAndNoticesList(t *testing.T) {
	s, st := newTestServer(t)
	ts := newTestUpstreamServer(t)
	s.cfg.Upstream.Feeds = []config.UpstreamFeed{
		{Repo: "wu529778790/panhub.shenzjd.com", URL: ts.URL},
	}
	do := loginDo(t, s)

	// 未登录：与现有 /api/v1/* 一致返回 401。
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/upstream/notices", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list code=%d want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/upstream/sync", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated sync code=%d want 401", rec.Code)
	}

	// 第一次手动同步：2 条提示落库。
	rec = do(http.MethodPost, "/api/v1/upstream/sync", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sync code=%d body=%s", rec.Code, rec.Body.String())
	}
	var syncResp struct {
		OK     bool     `json:"ok"`
		Feeds  int      `json:"feeds"`
		Added  int      `json:"added"`
		Failed int      `json:"failed"`
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if !syncResp.OK || syncResp.Feeds != 1 || syncResp.Added != 2 || syncResp.Failed != 0 || len(syncResp.Errors) != 0 {
		t.Fatalf("first sync resp=%+v body=%s", syncResp, rec.Body.String())
	}

	// 再次同步同一 atom：幂等，不重复新增。
	rec = do(http.MethodPost, "/api/v1/upstream/sync", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second sync code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Added != 0 || !syncResp.OK {
		t.Fatalf("idempotent sync resp=%+v", syncResp)
	}
	rows, err := st.ListUpstreamNotices(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("db notices=%d want 2", len(rows))
	}

	// 列表 API：字段风格与 search_api 一致（snake_case），按 id DESC。
	rec = do(http.MethodGet, "/api/v1/upstream/notices", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list code=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, key := range []string{`"items"`, `"count"`, `"repo"`, `"sha"`, `"kind"`, `"kind_label"`, `"plugin"`, `"title"`, `"seen_at"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("list response missing key %s: %s", key, raw)
		}
	}
	var listResp struct {
		Items []upstreamNoticeItem `json:"items"`
		Count int                  `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Count != 2 || len(listResp.Items) != 2 {
		t.Fatalf("list resp=%+v", listResp)
	}
	if listResp.Items[0].Kind != "removed" || listResp.Items[0].KindLabel != "移除源" ||
		listResp.Items[0].Plugin != "labi" || listResp.Items[0].Repo != "wu529778790/panhub.shenzjd.com" {
		t.Errorf("first (newest) notice=%+v", listResp.Items[0])
	}
	if listResp.Items[1].Kind != "added" || listResp.Items[1].KindLabel != "新增源" || listResp.Items[1].Title != "新增插件 488run" {
		t.Errorf("second notice=%+v", listResp.Items[1])
	}

	// limit 参数生效。
	rec = do(http.MethodGet, "/api/v1/upstream/notices?limit=1", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list limit code=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Count != 1 || len(listResp.Items) != 1 {
		t.Fatalf("limit=1 count=%d items=%d", listResp.Count, len(listResp.Items))
	}
}

func TestUpstreamSyncFeedFailureDoesNotCrash(t *testing.T) {
	s, st := newTestServer(t)
	// 关闭的 httptest 服务：连接被拒绝，模拟上游不可达。
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	s.cfg.Upstream.Feeds = []config.UpstreamFeed{{Repo: "wu529778790/panhub.shenzjd.com", URL: deadURL}}
	do := loginDo(t, s)

	rec := do(http.MethodPost, "/api/v1/upstream/sync", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sync code=%d body=%s", rec.Code, rec.Body.String())
	}
	var syncResp struct {
		OK     bool     `json:"ok"`
		Feeds  int      `json:"feeds"`
		Added  int      `json:"added"`
		Failed int      `json:"failed"`
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.OK || syncResp.Feeds != 1 || syncResp.Added != 0 || syncResp.Failed != 1 || len(syncResp.Errors) != 1 {
		t.Fatalf("failure resp=%+v body=%s", syncResp, rec.Body.String())
	}
	if rows, err := st.ListUpstreamNotices(t.Context(), 10); err != nil || len(rows) != 0 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	// 失败状态在 /sources 页可见，且页面仍正常渲染。
	rec = do(http.MethodGet, "/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources page after failure code=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "上游来源变更提示") {
		t.Errorf("sources page missing upstream section")
	}
}

func TestSourcesPageUpstreamNoticesSection(t *testing.T) {
	s, _ := newTestServer(t)
	ts := newTestUpstreamServer(t)
	s.cfg.Upstream.Feeds = []config.UpstreamFeed{
		{Repo: "wu529778790/panhub.shenzjd.com", URL: ts.URL},
	}
	do := loginDo(t, s)

	// 同步前：区块存在，空态文案。
	rec := do(http.MethodGet, "/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "上游来源变更提示") || !strings.Contains(body, "暂无上游变更提示") || !strings.Contains(body, "立即同步") {
		t.Errorf("empty upstream section missing: %s", body)
	}

	// 页面「立即同步」表单 POST → 303 回 /sources 带提示。
	rec = do(http.MethodPost, "/sources/upstream/sync", "", "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sync form code=%d want 303 body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/sources?msg=") {
		t.Errorf("sync redirect location=%q", loc)
	}

	// 同步后：提示表格渲染（新增源 / 移除源、插件名、标题、commit）。
	rec = do(http.MethodGet, "/sources", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources page after sync code=%d", rec.Code)
	}
	body = rec.Body.String()
	for _, want := range []string{
		"上游来源变更提示", "新增插件 488run", "移除失效插件 plugin/labi",
		"新增源", "移除源", "wu529778790/panhub.shenzjd.com",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "labi", "上次同步：",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sources page missing %q", want)
		}
	}
	if strings.Contains(body, "暂无上游变更提示") {
		t.Errorf("sources page should not show empty state after sync")
	}
}

func TestUpstreamLoopRunsAndStopsGracefully(t *testing.T) {
	s, st := newTestServer(t)
	ts := newTestUpstreamServer(t)
	s.cfg.Upstream.Feeds = []config.UpstreamFeed{{Repo: "Prowlarr/Indexers", URL: ts.URL}}
	s.cfg.Upstream.IntervalHours = 24

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.UpstreamLoop(ctx)
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := st.ListUpstreamNotices(context.Background(), 10)
		if err == nil && len(rows) == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("upstream loop did not sync notices in time (rows=%d err=%v)", len(rows), err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream loop did not exit after context cancel")
	}
}
