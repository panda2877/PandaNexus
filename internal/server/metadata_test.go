package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

// metaDo 登录后返回一个带 JSON 请求体的请求构造器。
func metaDo(t *testing.T, s *Server) func(method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	_ = s.auth.CreateAccount(t.Context(), "metauser", "password123")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=metauser&password=password123"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login code=%d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	return func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		}
		r.AddCookie(cookie)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr
	}
}

func TestMetadataOverviewAPI(t *testing.T) {
	s, _ := newTestServer(t)
	do := metaDo(t, s)

	rec := do(http.MethodGet, "/api/v1/metadata/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d body=%s", rec.Code, rec.Body.String())
	}
	var ov map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("overview 不是合法 JSON: %v", err)
	}
	if ov["source"] != "tmdb" {
		t.Errorf("overview source = %v, want tmdb", ov["source"])
	}

	for _, p := range []string{"/api/v1/metadata/items", "/api/v1/metadata/missing", "/api/v1/metadata/tasks"} {
		if rec := do(http.MethodGet, p, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s code=%d", p, rec.Code)
		}
	}
}

func TestMetadataLockAPI(t *testing.T) {
	s, st := newTestServer(t)
	do := metaDo(t, s)

	id, err := st.InsertMediaItem(t.Context(), store.MediaItem{Kind: "movie", Title: "星际穿越", Year: 2014, TMDBID: 157336})
	if err != nil {
		t.Fatal(err)
	}
	idStr := strconv.FormatInt(id, 10)

	// 非法字段 → 400
	rec := do(http.MethodPut, "/api/v1/metadata/locks", `{"media_item_id":`+idStr+`,"field":"bad_field","value":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法字段应 400，code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 合法字段 → 200 并落库
	rec = do(http.MethodPut, "/api/v1/metadata/locks", `{"media_item_id":`+idStr+`,"field":"title","value":"人工标题"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("锁定应 200，code=%d body=%s", rec.Code, rec.Body.String())
	}
	locked, err := st.ListLockedFields(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if locked["title"] != "人工标题" {
		t.Errorf("锁定未落库: %v", locked)
	}

	// 查询
	if rec := do(http.MethodGet, "/api/v1/metadata/locks?media_item_id="+idStr, ""); rec.Code != http.StatusOK {
		t.Fatalf("locks 查询 code=%d", rec.Code)
	}

	// 解除
	rec = do(http.MethodDelete, "/api/v1/metadata/locks?media_item_id="+idStr+"&field=title", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("解锁 code=%d body=%s", rec.Code, rec.Body.String())
	}
	locked, _ = st.ListLockedFields(t.Context(), id)
	if len(locked) != 0 {
		t.Errorf("解锁后应无锁定字段，得到 %v", locked)
	}
}

func TestMetadataScrapeAllWithoutItems(t *testing.T) {
	s, _ := newTestServer(t)
	do := metaDo(t, s)
	rec := do(http.MethodPost, "/api/v1/metadata/scrape-all", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape-all code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["queued"].(float64) != 0 {
		t.Errorf("无条目时 queued 应为 0，得到 %v", out["queued"])
	}
}

func TestMetadataPageRenders(t *testing.T) {
	s, st := newTestServer(t)
	do := metaDo(t, s)
	// 造一个条目：确保列表分支（range .Items）真的被渲染，避免模板错误只在有数据时暴露。
	if _, err := st.InsertMediaItem(t.Context(), store.MediaItem{
		Kind: "movie", Title: "星际穿越", Year: 2014, TMDBID: 157336,
		StrmRelPath: "电影/科幻/星际穿越 (2014)/星际穿越 (2014).strm", State: "已整理",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertLockedField(t.Context(), store.LockedField{MediaItemID: 1, Field: "title", Value: "人工标题"}); err != nil {
		t.Fatal(err)
	}
	rec := do(http.MethodGet, "/metadata", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("页面 code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"元数据刮削", "缺失元数据", "命中率", "星际穿越", "人工标题", "电影/科幻/星际穿越 (2014)"} {
		if !strings.Contains(body, want) {
			t.Errorf("页面缺少 %s", want)
		}
	}
}
