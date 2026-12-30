package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// fakeCDNURL 是假直链：视同凭据，任何响应体里都不该出现它。
const fakeCDNURL = "https://cdn.example.invalid/p115/v1?f=1&t=9999999999&sign=SUPERSECRET"

// newLibraryTestServer 造带换链前缀的测试服务（默认配置里 PlayBaseURL 为空）。
func newLibraryTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = dir + "/media"
	cfg.Search.Sources = nil
	cfg.Playback.BaseURL = "https://hub.example.invalid/play"
	return New(cfg, st, "test"), st
}

// seedLibrary 造两个条目：redirect 链路（可播）+ direct 链路（已失效）。
func seedLibrary(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	id1, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "星际穿越", Year: 2014, Category: "科幻", State: "已入库",
		P115FileID: "f-1", P115Pickcode: "pc-redir",
		StrmRelPath: "电影/科幻/星际穿越 (2014)/星际穿越 (2014).strm",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: id1, Pickcode: "pc-redir", Mode: store.LinkModeRedirect,
		URL: "https://cdn.example.invalid/redir?t=1&sign=REDIRSIGN", URLHash: "h-1",
		ExpiresAt: "2026-12-30T10:00:00Z", CheckResult: store.LinkCheckOK,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMetadataTask(ctx, store.MetadataTask{
		MediaItemID: id1, TMDBID: 157336, Kind: "movie", Lang: "zh-CN", State: "done",
	}); err != nil {
		t.Fatal(err)
	}

	id2, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "流浪地球", Year: 2019, Category: "科幻", State: "降级",
		P115FileID: "f-2", P115Pickcode: "pc-direct",
		StrmRelPath: "电影/科幻/流浪地球 (2019)/流浪地球 (2019).strm",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: id2, Pickcode: "pc-direct", Mode: store.LinkModeDirect,
		URL: fakeCDNURL, URLHash: "h-2",
		ExpiresAt: "2026-12-30T10:00:00Z", CheckResult: store.LinkCheckLinkInvalid,
	}); err != nil {
		t.Fatal(err)
	}
}

// 概览接口：总数、状态分布、分类分布、最近新增。
func TestLibraryOverviewAPI(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	do := login(t, s)

	rec := do(http.MethodGet, "/api/v1/library/overview")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d body=%s", rec.Code, rec.Body.String())
	}
	var ov struct {
		Total      int            `json:"total"`
		ByState    map[string]int `json:"by_state"`
		ByCategory map[string]int `json:"by_category"`
		Recent     []struct {
			ID        int64  `json:"id"`
			Title     string `json:"title"`
			Year      int    `json:"year"`
			Kind      string `json:"kind"`
			Category  string `json:"category"`
			State     string `json:"state"`
			CreatedAt string `json:"created_at"`
		} `json:"recent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("overview 不是合法 JSON: %v", err)
	}
	if ov.Total != 2 {
		t.Errorf("total = %d，期望 2", ov.Total)
	}
	if ov.ByState["已入库"] != 1 || ov.ByState["降级"] != 1 {
		t.Errorf("by_state = %v", ov.ByState)
	}
	if ov.ByCategory["科幻"] != 2 {
		t.Errorf("by_category = %v", ov.ByCategory)
	}
	if len(ov.Recent) != 2 {
		t.Fatalf("recent = %d 条，期望 2", len(ov.Recent))
	}
	if ov.Recent[0].Title == "" || ov.Recent[0].CreatedAt == "" {
		t.Errorf("recent 缺字段: %+v", ov.Recent[0])
	}
}

// 搜索接口：命中中文标题，给出可播地址与元数据状态；direct 模式不给直链原文。
func TestLibrarySearchAPI(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	do := login(t, s)

	rec := do(http.MethodGet, "/api/v1/library/search?q=%E6%98%9F%E9%99%85")
	if rec.Code != http.StatusOK {
		t.Fatalf("search code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Query string `json:"query"`
		Items []struct {
			ID           int64  `json:"id"`
			Title        string `json:"title"`
			Year         int    `json:"year"`
			State        string `json:"state"`
			PlayableURL  string `json:"playable_url"`
			PlayableNote string `json:"playable_note"`
			MetaState    string `json:"metadata_state"`
			LinkState    string `json:"link_state"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("search 不是合法 JSON: %v", err)
	}
	if out.Query != "星际" {
		t.Errorf("query = %q", out.Query)
	}
	if len(out.Items) != 1 {
		t.Fatalf("items = %d 条，期望 1", len(out.Items))
	}
	it := out.Items[0]
	if it.Title != "星际穿越" || it.Year != 2014 || it.State != "已入库" {
		t.Errorf("条目字段不对: %+v", it)
	}
	if it.PlayableURL != "https://hub.example.invalid/play/pc-redir" {
		t.Errorf("playable_url = %q", it.PlayableURL)
	}
	if it.PlayableNote == "" {
		t.Errorf("playable_note 为空")
	}
	if it.MetaState != "done" {
		t.Errorf("metadata_state = %q", it.MetaState)
	}
	if it.LinkState != "ok" {
		t.Errorf("link_state = %q", it.LinkState)
	}

	// direct 模式：不给直链原文，只给说明。
	rec = do(http.MethodGet, "/api/v1/library/search?q=%E6%B5%81%E6%B5%AA")
	if rec.Code != http.StatusOK {
		t.Fatalf("search code=%d", rec.Code)
	}
	out.Items = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("items = %d 条，期望 1", len(out.Items))
	}
	if out.Items[0].PlayableURL != "" {
		t.Errorf("direct 模式不应给可播地址：%q", out.Items[0].PlayableURL)
	}
	if !strings.Contains(out.Items[0].PlayableNote, "已回写直链") {
		t.Errorf("playable_note = %q", out.Items[0].PlayableNote)
	}

	// 空关键词：返回空列表，不报错。
	rec = do(http.MethodGet, "/api/v1/library/search")
	if rec.Code != http.StatusOK {
		t.Fatalf("空关键词 code=%d", rec.Code)
	}
	out.Items = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 0 {
		t.Errorf("空关键词应无结果：%+v", out.Items)
	}
}

// 链路健康接口：四类计数、失效比例、阈值与失效条目列表。
func TestLibraryHealthAPI(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	do := login(t, s)

	rec := do(http.MethodGet, "/api/v1/library/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("health code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Total        int            `json:"total"`
		Counts       map[string]int `json:"counts"`
		InvalidRatio float64        `json:"invalid_ratio"`
		Threshold    float64        `json:"threshold"`
		Exceeded     bool           `json:"exceeded"`
		Items        []struct {
			ID        int64  `json:"id"`
			Title     string `json:"title"`
			LinkState string `json:"link_state"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("health 不是合法 JSON: %v", err)
	}
	if out.Total != 2 {
		t.Errorf("total = %d，期望 2（两条链路都检测过）", out.Total)
	}
	if out.Counts["ok"] != 1 || out.Counts["link_invalid"] != 1 {
		t.Errorf("counts = %v", out.Counts)
	}
	if _, ok := out.Counts["resource_deleted"]; !ok {
		t.Errorf("counts 缺 resource_deleted: %v", out.Counts)
	}
	if _, ok := out.Counts["unknown"]; !ok {
		t.Errorf("counts 缺 unknown: %v", out.Counts)
	}
	if _, ok := out.Counts["empty"]; !ok {
		t.Errorf("counts 缺 empty: %v", out.Counts)
	}
	if out.InvalidRatio != 0.5 {
		t.Errorf("invalid_ratio = %v，期望 0.5", out.InvalidRatio)
	}
	if out.Threshold != 0.01 {
		t.Errorf("threshold = %v，期望 0.01", out.Threshold)
	}
	if !out.Exceeded {
		t.Errorf("失效比例 50%% 应超阈值")
	}
	if len(out.Items) != 1 || out.Items[0].Title != "流浪地球" || out.Items[0].LinkState != "link_invalid" {
		t.Errorf("失效条目 = %+v", out.Items)
	}
}

// 三个接口都要求登录：未登录一律 401。
func TestLibraryAPIsRequireAuth(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	for _, path := range []string{
		"/api/v1/library/overview",
		"/api/v1/library/search?q=%E6%98%9F%E9%99%85",
		"/api/v1/library/health",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 未登录应 401，实际 %d", path, rec.Code)
		}
	}
}

// 响应体与页面都不得出现完整 CDN 直链（视同凭据）。
func TestLibraryResponsesHideDirectURL(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	do := login(t, s)

	for _, path := range []string{
		"/api/v1/library/overview",
		"/api/v1/library/search?q=%E6%B5%81%E6%B5%AA",
		"/api/v1/library/health",
		"/library",
		"/library?q=%E6%B5%81%E6%B5%AA",
	} {
		rec := do(http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s code=%d body=%s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, fakeCDNURL) {
			t.Errorf("%s 泄露了完整直链", path)
		}
		if strings.Contains(body, "SUPERSECRET") || strings.Contains(body, "sign=") {
			t.Errorf("%s 泄露了直链参数：%s", path, body)
		}
	}
}

// 页面渲染：四个区块 + 搜索结果 + 链路健康都出现。
func TestLibraryPageRenders(t *testing.T) {
	s, st := newLibraryTestServer(t)
	seedLibrary(t, st)
	do := login(t, s)

	rec := do(http.MethodGet, "/library?q=%E6%98%9F%E9%99%85")
	if rec.Code != http.StatusOK {
		t.Fatalf("页面 code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"媒体库", "分类分布", "状态分布", "最近新增", "链路健康",
		"星际穿越", "流浪地球", "科幻", "https://hub.example.invalid/play/pc-redir",
		// 失效比例与阈值按百分比展示（1 条失效 / 2 条已检测 = 50%，阈值 1%）。
		"50.00%", "1.00%",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("页面缺少 %s", want)
		}
	}
	// 模板格式化出错时 Go 会打出 %!f(...) 这类占位残留。
	if strings.Contains(body, "%!") {
		t.Errorf("页面存在模板格式化残留：%s", body)
	}
}
