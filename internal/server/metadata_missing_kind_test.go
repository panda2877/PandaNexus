package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

// TestMetadataMissingKindFilterAPI ?kind= 过滤 + overview 的 missing_by_kind（BR-4.4）。
func TestMetadataMissingKindFilterAPI(t *testing.T) {
	s, st := newTestServer(t)
	do := metaDo(t, s)

	id1, err := st.InsertMediaItem(t.Context(), store.MediaItem{Kind: "movie", Title: "星际穿越", Year: 2014})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.InsertMediaItem(t.Context(), store.MediaItem{Kind: "movie", Title: "沙丘", Year: 2021})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMetadataMissing(t.Context(), id1, "tmdb_not_found", store.MissingKindNotFound); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMetadataMissing(t.Context(), id2, "fetch_error: timeout", store.MissingKindFetchError); err != nil {
		t.Fatal(err)
	}

	// 不传 kind → 全部
	rec := do(http.MethodGet, "/api/v1/metadata/missing", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("missing code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []store.MetadataMissingRecord `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 2 {
		t.Fatalf("不传 kind 应返回 2 条，得到 %d 条", len(out.Items))
	}

	// kind=not_found → 只返回未命中
	rec = do(http.MethodGet, "/api/v1/metadata/missing?kind=not_found", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("missing?kind code=%d body=%s", rec.Code, rec.Body.String())
	}
	out.Items = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("kind=not_found 应返回 1 条，得到 %d 条", len(out.Items))
	}
	if out.Items[0].MissingKind != store.MissingKindNotFound {
		t.Errorf("MissingKind = %q, want %q", out.Items[0].MissingKind, store.MissingKindNotFound)
	}
	if out.Items[0].Title != "星际穿越" {
		t.Errorf("标题 = %q, want 星际穿越", out.Items[0].Title)
	}

	// 非法 kind → 400
	rec = do(http.MethodGet, "/api/v1/metadata/missing?kind=bogus", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法 kind 应 400，得到 %d body=%s", rec.Code, rec.Body.String())
	}

	// overview 带 missing_by_kind 分布
	rec = do(http.MethodGet, "/api/v1/metadata/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d", rec.Code)
	}
	var ov struct {
		MissingByKind map[string]int `json:"missing_by_kind"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.MissingByKind[store.MissingKindNotFound] != 1 || ov.MissingByKind[store.MissingKindFetchError] != 1 {
		t.Errorf("missing_by_kind = %v, want not_found=1 fetch_error=1", ov.MissingByKind)
	}
}

// TestMetadataPageKindFilter 页面缺失表格有「类型」列与按类型过滤下拉。
func TestMetadataPageKindFilter(t *testing.T) {
	s, st := newTestServer(t)
	do := metaDo(t, s)

	id1, err := st.InsertMediaItem(t.Context(), store.MediaItem{Kind: "movie", Title: "星际穿越", Year: 2014})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.InsertMediaItem(t.Context(), store.MediaItem{Kind: "movie", Title: "沙丘", Year: 2021})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMetadataMissing(t.Context(), id1, "tmdb_not_found", store.MissingKindNotFound); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMetadataMissing(t.Context(), id2, "fetch_error: timeout", store.MissingKindFetchError); err != nil {
		t.Fatal(err)
	}

	rec := do(http.MethodGet, "/metadata", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("页面 code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// 类型列的中文标签 + 过滤下拉
	for _, want := range []string{"未命中", "取数失败", "落盘失败", "未知", `name="kind"`, `action="/metadata"`} {
		if !strings.Contains(body, want) {
			t.Errorf("页面缺少 %s", want)
		}
	}
	if !strings.Contains(body, "星际穿越") || !strings.Contains(body, "沙丘") {
		t.Errorf("未过滤时应展示全部缺失记录")
	}

	// 按类型过滤：只显示未命中那条
	rec = do(http.MethodGet, "/metadata?kind=not_found", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("过滤页面 code=%d body=%s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	if !strings.Contains(body, "星际穿越") {
		t.Errorf("过滤后应显示未命中的条目")
	}
	if strings.Contains(body, "沙丘") {
		t.Errorf("过滤后不应显示其他类型的缺失记录")
	}
}
