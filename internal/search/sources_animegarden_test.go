package search

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const animeGardenFixture = `{
  "status": "OK",
  "resources": [
    {
      "id": 2468340,
      "provider": "dmhy",
      "providerId": "729090",
      "title": "【喵萌奶茶屋】★01月新番★[葬送的芙莉莲 / Sousou no Frieren][29-38][BDRip][1080p][简日双语]",
      "href": "https://share.dmhy.org/topics/view/729090_01_Sousou_no_Frieren_29-38_BDRip_1080p.html",
      "type": "合集",
      "magnet": "magnet:?xt=urn:btih:RHRT5DVMFSXTE4VL2H3OYDCIHPHWH7OT",
      "size": 8160437248,
      "createdAt": "2026-10-17T15:42:00.000Z",
      "fetchedAt": "2026-10-17T15:45:00.010Z",
      "publisher": {"id": 26, "name": "nekomoekissaten"},
      "fansub": {"id": 20, "name": "喵萌奶茶屋"}
    },
    {
      "id": 1002,
      "provider": "test",
      "title": "测试番 1080p 种子直链",
      "href": "https://example.test/download/1002.torrent",
      "type": "动画",
      "magnets": ["magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"],
      "size": 1048576,
      "createdAt": "2026-10-18T00:00:00.000Z"
    },
    {
      "id": 1003,
      "provider": "test",
      "title": "无可用链接条目",
      "href": "https://example.test/topics/view/1003.html",
      "size": 0,
      "createdAt": "2026-10-19T00:00:00.000Z"
    }
  ],
  "pagination": {"page": 1, "pageSize": 20, "complete": false},
  "filter": {"search": ["葬送的芙莉莲"]}
}`

func TestAnimeGardenSourceFetchAndNormalize(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, animeGardenFixture)
	}))
	defer srv.Close()

	specs := []SourceSpec{
		{Name: "ag", Kind: "animegarden", URL: srv.URL + "/resources", Enabled: true, Priority: 45},
	}
	srcs := BuildSources(specs, srv.Client())
	if len(srcs) != 1 {
		t.Fatalf("BuildSources len = %d, want 1", len(srcs))
	}
	src := srcs[0]
	if src.Meta().Kind != "animegarden" {
		t.Fatalf("meta.Kind = %q, want animegarden", src.Meta().Kind)
	}
	items, err := src.Fetch(context.Background(), "葬送的芙莉莲")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	if gotPath != "/resources" || !strings.Contains(gotQuery, "search=") || !strings.Contains(gotQuery, "pageSize=20") {
		t.Fatalf("request path=%q query=%q", gotPath, gotQuery)
	}

	norm, invalid := NormalizeWithStats("ag", items)
	if len(norm) != 2 || invalid != 1 {
		t.Fatalf("valid=%d invalid=%d, want 2/1", len(norm), invalid)
	}
	first := norm[0]
	if first.PanType != "magnet" || first.Quality != "1080p" {
		t.Fatalf("first = %+v", first)
	}
	if first.InfoHash != "89e33e8eac2caf3272abd1f6ec0c483bcf63fdd3" {
		t.Fatalf("first infohash decoded = %q", first.InfoHash)
	}
	if first.Size != "7.60 GiB" {
		t.Fatalf("first size = %q, want 7.60 GiB", first.Size)
	}
	if first.PublishedAt != "2026-10-17T15:42:00.000Z" {
		t.Fatalf("first publishedAt = %q", first.PublishedAt)
	}
	if first.ShareURL != "magnet:?xt=urn:btih:89e33e8eac2caf3272abd1f6ec0c483bcf63fdd3" {
		t.Fatalf("first shareURL = %q", first.ShareURL)
	}
	if norm[1].PanType != "magnet" || norm[1].InfoHash != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("second = %+v", norm[1])
	}
}

func TestAnimeGardenSourceOptionsAndErrors(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		switch r.URL.Path {
		case "/custom":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"status":"OK","resources":[]}`)
		case "/badstatus":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"status":"ERROR","message":"mock fail","resources":[]}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	srcs := BuildSources([]SourceSpec{{
		Name: "ag-opt", Kind: "animegarden", Enabled: true,
		Options: map[string]string{"base_url": srv.URL + "/custom", "page_size": "5"},
	}}, srv.Client())
	if len(srcs) != 1 {
		t.Fatalf("BuildSources len = %d, want 1", len(srcs))
	}
	items, err := srcs[0].Fetch(context.Background(), "frieren")
	if err != nil {
		t.Fatalf("Fetch custom base: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %d, want 0", len(items))
	}
	if !strings.Contains(gotQuery, "pageSize=5") || !strings.Contains(gotQuery, "search=frieren") {
		t.Fatalf("query = %q", gotQuery)
	}

	// 无关键词探测（CheckSource 空关键词）也应正常请求。
	gotQuery = ""
	if _, err := srcs[0].Fetch(context.Background(), ""); err != nil {
		t.Fatalf("Fetch probe: %v", err)
	}
	if strings.Contains(gotQuery, "search=") {
		t.Fatalf("empty keyword should not set search, query=%q", gotQuery)
	}

	badStatus := BuildSources([]SourceSpec{{Name: "ag-bad", Kind: "animegarden", URL: srv.URL + "/badstatus", Enabled: true}}, srv.Client())
	if _, err := badStatus[0].Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "mock fail") {
		t.Fatalf("bad status err = %v", err)
	}
	httpErr := BuildSources([]SourceSpec{{Name: "ag-500", Kind: "animegarden", URL: srv.URL + "/500", Enabled: true}}, srv.Client())
	if _, err := httpErr[0].Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("http 500 err = %v", err)
	}
}
