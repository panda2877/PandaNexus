package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/report"
)

func TestReportsDayAndExportAPI(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Format("20060102")
	round := report.Round{
		ID: "health-test-1", StartedAt: now.Format(time.RFC3339Nano), ElapsedMS: 40, OK: false,
		Items: []report.Item{
			{Target: "central", Kind: "alive", Result: "ok", ElapsedMS: 3, Detail: "ok", Raw: "HTTP 200 central"},
			{Target: "tmdb", Kind: "deep", Result: "timeout", ElapsedMS: 4000, Detail: "超时", Raw: "dial timeout raw tmdb"},
		},
	}
	if err := s.Report().AppendRound(ctx, round); err != nil {
		t.Fatal(err)
	}
	_ = st

	// 匿名访问 API：401（withAuth）。
	anon := httptest.NewRecorder()
	s.Handler().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/v1/reports/day?day="+day, nil))
	anonExp := httptest.NewRecorder()
	s.Handler().ServeHTTP(anonExp, httptest.NewRequest(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day, nil))
	if anon.Code != http.StatusUnauthorized || anonExp.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous auth code day=%d export=%d", anon.Code, anonExp.Code)
	}

	do := login(t, s)

	// 按日 + 按服务回看。
	rec := do(http.MethodGet, "/api/v1/reports/day?day="+day+"&service=tmdb")
	if rec.Code != http.StatusOK {
		t.Fatalf("day code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "dial timeout raw tmdb") || strings.Contains(body, `"central"`) {
		t.Errorf("day api filter mismatch: %s", body)
	}
	if r := do(http.MethodGet, "/api/v1/reports/day?day=bad"); r.Code != http.StatusBadRequest {
		t.Errorf("invalid day code=%d want 400", r.Code)
	}
	if r := do(http.MethodGet, "/api/v1/reports/day"); r.Code != http.StatusBadRequest {
		t.Errorf("missing day code=%d want 400", r.Code)
	}
	if r := do(http.MethodGet, "/api/v1/reports/day?day=20000101"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"items": []`) {
		t.Errorf("empty day code=%d body=%s", r.Code, r.Body.String())
	}

	// 导出（json + md + 服务过滤）。
	md := do(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day+"&format=md&service=tmdb")
	if md.Code != http.StatusOK || !strings.Contains(md.Header().Get("Content-Type"), "text/markdown") {
		t.Fatalf("md export code=%d ct=%s", md.Code, md.Header().Get("Content-Type"))
	}
	if !strings.Contains(md.Body.String(), "tmdb=1") || strings.Contains(md.Body.String(), "central=1") {
		t.Errorf("md export filter mismatch: %s", md.Body.String())
	}
	js := do(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day+"&format=json")
	if js.Code != http.StatusOK || !strings.Contains(js.Body.String(), `"total": 2`) {
		t.Errorf("json export code=%d body=%s", js.Code, js.Body.String())
	}
	if r := do(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day+"&format=xml"); r.Code != http.StatusBadRequest {
		t.Errorf("bad format code=%d want 400", r.Code)
	}
	if r := do(http.MethodGet, "/api/v1/reports/export?from=bad&to="+day); r.Code != http.StatusBadRequest {
		t.Errorf("bad from code=%d want 400", r.Code)
	}

	// /reports 页面：表单 + 结果展示。
	page := do(http.MethodGet, "/reports?day="+day+"&service=tmdb")
	if page.Code != http.StatusOK {
		t.Fatalf("page code=%d", page.Code)
	}
	html := page.Body.String()
	if !strings.Contains(html, "按日 / 按服务回看") || !strings.Contains(html, "dial timeout raw tmdb") {
		t.Errorf("reports page missing lookup form/result")
	}
	if strings.Contains(html, "HTTP 200 central") {
		t.Errorf("reports page should filter to service tmdb")
	}
	if r := do(http.MethodGet, "/reports"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "导出健康摘要") {
		t.Errorf("reports page default code=%d", r.Code)
	}
}
