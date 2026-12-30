package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSnapshotAPIAuthAndCRUD(t *testing.T) {
	s, st := newTestServer(t)

	// 匿名 API 一律 401；页面 303 到 /login。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/snapshots"},
		{http.MethodPost, "/api/v1/snapshots"},
		{http.MethodGet, "/api/v1/snapshots/diff?a=1&b=2"},
		{http.MethodGet, "/api/v1/snapshots/1"},
	} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("匿名 %s %s: code=%d want 401", tc.method, tc.path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/snapshots", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("匿名 /snapshots: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	do := login(t, s)
	// POST /api/v1/snapshots 创建（真实采集，newTestServer 里配了 *.APIKey=SECRET）。
	rec = do(http.MethodPost, "/api/v1/snapshots")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var created snapshotSummaryJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID <= 0 || len(created.SHA) != 64 {
		t.Fatalf("created=%+v", created)
	}

	// GET 列表。
	rec = do(http.MethodGet, "/api/v1/snapshots")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code=%d", rec.Code)
	}
	var listResp struct {
		Items []snapshotSummaryJSON `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != created.ID {
		t.Fatalf("list items=%+v", listResp.Items)
	}

	// GET 详情：内容脱敏，凭据 SECRET 不得出现。
	rec = do(http.MethodGet, "/api/v1/snapshots/"+itoa(created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("get: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatalf("快照详情泄露凭据: %s", rec.Body.String())
	}
	var detail struct {
		Content map[string]any `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if _, ok := detail.Content["central"]; !ok {
		t.Fatalf("详情缺少 central: %s", rec.Body.String())
	}

	// 直接插入第二份快照（内容改动）验证 diff 端点。
	var content map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &content)
	snapObj := map[string]any{
		"central":                    map[string]any{"server_addr": "127.0.0.1:9090"},
		"emby_switches":              map[string]any{"prewarm": false},
		"exposures":                  []string{},
		"classify_rules":             []string{},
		"proxy_subscription_summary": "x",
	}
	_ = content
	b, _ := json.Marshal(snapObj)
	id2, err := st.InsertConfigSnapshot(t.Context(), "sha-second", string(b))
	if err != nil {
		t.Fatal(err)
	}
	rec = do(http.MethodGet, "/api/v1/snapshots/diff?a="+itoa(created.ID)+"&b="+itoa(id2))
	if rec.Code != http.StatusOK {
		t.Fatalf("diff: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var diffResp snapshotDiffResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &diffResp); err != nil {
		t.Fatal(err)
	}
	if diffResp.Equal || len(diffResp.Diff) == 0 {
		t.Fatalf("diff 应为非空: %+v", diffResp)
	}
	// 同快照自比无差异。
	rec = do(http.MethodGet, "/api/v1/snapshots/diff?a="+itoa(created.ID)+"&b="+itoa(created.ID))
	_ = json.Unmarshal(rec.Body.Bytes(), &diffResp)
	if !diffResp.Equal || len(diffResp.Diff) != 0 {
		t.Fatalf("自比应有差异为空: %+v", diffResp)
	}
	// 不存在的 id → 404；缺参数 → 400。
	if rec = do(http.MethodGet, "/api/v1/snapshots/99999"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing get code=%d", rec.Code)
	}
	if rec = do(http.MethodGet, "/api/v1/snapshots/diff?a=1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("diff bad params code=%d", rec.Code)
	}
}

func TestSnapshotsPage(t *testing.T) {
	s, _ := newTestServer(t)
	do := login(t, s)
	// 页面创建 → 303 回 /snapshots。
	rec := do(http.MethodPost, "/snapshots")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/snapshots?msg=") {
		t.Fatalf("page create: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	rec = do(http.MethodGet, "/snapshots")
	if rec.Code != http.StatusOK {
		t.Fatalf("page: code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"配置快照", "立即采集快照", "历史快照", `href="/snapshots"`} {
		if !strings.Contains(body, want) {
			t.Errorf("snapshots 页缺少 %q", want)
		}
	}
	// 用两份快照渲染 diff（a=1, b=1 自比 → 无差异）。
	rec = do(http.MethodGet, "/snapshots?a=1&b=1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "无差异") {
		t.Fatalf("diff page: code=%d", rec.Code)
	}
}
