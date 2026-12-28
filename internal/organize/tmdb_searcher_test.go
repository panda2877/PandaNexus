package organize

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func tmdbTestServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)
	return srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestTMDBSearchMergeMovieTVWithYearAndDetails(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
	)
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.URL.Query().Get("api_key") != "v3key" {
			t.Errorf("missing api_key: %s", r.URL.RawQuery)
		}
		switch r.URL.Path {
		case "/search/movie":
			if got := r.URL.Query().Get("year"); got != "2014" {
				t.Errorf("movie year = %q, want 2014", got)
			}
			if got := r.URL.Query().Get("query"); got != "星际穿越" {
				t.Errorf("movie query = %q", got)
			}
			writeJSON(w, map[string]any{
				"results": []map[string]any{
					{"id": 157336, "title": "星际穿越", "original_title": "Interstellar", "release_date": "2014-11-05", "original_language": "en", "overview": "search overview"},
				},
			})
		case "/search/tv":
			if got := r.URL.Query().Get("first_air_date_year"); got != "2014" {
				t.Errorf("tv first_air_date_year = %q, want 2014", got)
			}
			writeJSON(w, map[string]any{
				"results": []map[string]any{
					{"id": 999, "name": "某剧", "original_name": "Some Show", "first_air_date": "2014-01-01", "original_language": "ja", "origin_country": []string{"JP"}},
				},
			})
		case "/movie/157336":
			if got := r.URL.Query().Get("language"); got != "zh-CN" {
				t.Errorf("movie detail language = %q", got)
			}
			writeJSON(w, map[string]any{
				"id":                157336,
				"title":             "星际穿越",
				"original_title":    "Interstellar",
				"release_date":      "2014-11-05",
				"original_language": "en",
				"production_countries": []map[string]any{
					{"iso_3166_1": "US", "name": "United States of America"},
					{"iso_3166_1": "GB", "name": "United Kingdom"},
				},
				"genres":   []map[string]any{{"name": "科幻"}, {"name": "冒险"}},
				"overview": "detail overview",
			})
		case "/tv/999":
			writeJSON(w, map[string]any{
				"id":                999,
				"name":              "某剧",
				"original_name":     "Some Show",
				"first_air_date":    "2014-01-01",
				"original_language": "ja",
				"origin_country":    []string{"JP"},
				"genres":            []map[string]any{{"name": "动画"}},
				"overview":          "tv overview",
			})
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})

	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: "v3key", BaseURL: srv.URL})
	cands, err := s.Search(context.Background(), "星际穿越", 2014, "")
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("len(cands) = %d, want 2", len(cands))
	}
	if cands[0].Kind != KindMovie || cands[0].TMDBID != 157336 {
		t.Errorf("cand[0] = %+v, want movie first", cands[0])
	}
	if cands[1].Kind != KindSeries || cands[1].TMDBID != 999 {
		t.Errorf("cand[1] = %+v, want series", cands[1])
	}
	m := cands[0]
	if m.Country != "US" || m.Language != "en" || m.Year != 2014 {
		t.Errorf("movie detail fields wrong: %+v", m)
	}
	if len(m.Genres) != 2 || m.Genres[0] != "科幻" {
		t.Errorf("movie genres = %v", m.Genres)
	}
	if m.Overview != "detail overview" || m.OriginalTitle != "Interstellar" {
		t.Errorf("movie overview/orig = %+v", m)
	}
	tv := cands[1]
	if tv.Country != "JP" || len(tv.Genres) != 1 || tv.Genres[0] != "动画" {
		t.Errorf("tv detail fields wrong: %+v", tv)
	}
	// 查询详情时不能再带 year 参数，且应存在 movie/tv 搜索请求
	joined := strings.Join(requests, "\n")
	if !strings.Contains(joined, "/search/movie?") || !strings.Contains(joined, "/search/tv?") {
		t.Errorf("requests = %v", requests)
	}
}

func TestTMDBSearchKindSpecific(t *testing.T) {
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/tv":
			writeJSON(w, map[string]any{"results": []map[string]any{{"id": 1, "name": "OnlyTV"}}})
		case "/search/movie":
			t.Errorf("kind=series should not call /search/movie")
		case "/tv/1":
			writeJSON(w, map[string]any{"id": 1, "name": "OnlyTV"})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: "k", BaseURL: srv.URL})
	cands, err := s.Search(context.Background(), "x", 0, KindSeries)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(cands) != 1 || cands[0].Kind != KindSeries {
		t.Fatalf("cands = %+v", cands)
	}
	if strings.Contains(cands[0].Title, "?") {
		t.Errorf("bad title %q", cands[0].Title)
	}
}

func TestTMDBSearchByIMDBAndQueryAutoDetect(t *testing.T) {
	var findCount int
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/find/"):
			findCount++
			if strings.TrimPrefix(r.URL.Path, "/find/") != "tt0816692" {
				t.Errorf("imdb path = %s", r.URL.Path)
			}
			if got := r.URL.Query().Get("external_source"); got != "imdb_id" {
				t.Errorf("external_source = %q", got)
			}
			writeJSON(w, map[string]any{
				"movie_results": []map[string]any{
					{"id": 157336, "title": "星际穿越", "original_title": "Interstellar", "release_date": "2014-11-05", "original_language": "en"},
				},
				"tv_results": []map[string]any{
					{"id": 2, "name": "TV", "first_air_date": "2020-01-01"},
				},
			})
		case r.URL.Path == "/movie/157336":
			// 详情失败也应降级保留搜索结果
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.URL.Path == "/tv/2":
			writeJSON(w, map[string]any{"id": 2, "name": "TV", "genres": []map[string]any{{"name": "剧"}}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: "k", BaseURL: srv.URL})

	cands, err := s.SearchByIMDB(context.Background(), "tt0816692")
	if err != nil {
		t.Fatalf("SearchByIMDB err: %v", err)
	}
	if len(cands) != 2 || cands[0].Kind != KindMovie || cands[1].Kind != KindSeries {
		t.Fatalf("cands = %+v", cands)
	}
	// 详情失败降级：保留搜索阶段字段
	if cands[0].Title != "星际穿越" || cands[0].Year != 2014 || cands[0].Language != "en" {
		t.Errorf("degrade fields lost: %+v", cands[0])
	}
	if len(cands[0].Genres) != 0 {
		t.Errorf("genres should stay empty on detail failure: %v", cands[0].Genres)
	}

	// query 自动识别 IMDb（忽略大小写与前后空格）
	got, err := s.Search(context.Background(), "  TT0816692  ", 0, "")
	if err != nil {
		t.Fatalf("Search imdb err: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got = %+v", got)
	}
	if findCount != 2 {
		t.Errorf("findCount = %d, want 2", findCount)
	}
}

func TestTMDBV4BearerHeader(t *testing.T) {
	token := "eyJhbGciOiJIUzI1NiJ9.payload.sig"
	var sawAuth, sawKey bool
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+token {
			sawAuth = true
		}
		if r.URL.Query().Get("api_key") != "" {
			sawKey = true
		}
		writeJSON(w, map[string]any{"results": []map[string]any{
			{"id": 5, "title": "M", "release_date": "2000-01-01"},
		}})
	})
	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: token, BaseURL: srv.URL, MaxDetail: 0})
	cands, err := s.Search(context.Background(), "M", 0, KindMovie)
	if err != nil || len(cands) == 0 {
		t.Fatalf("cands=%v err=%v", cands, err)
	}
	if !sawAuth {
		t.Errorf("Authorization Bearer header not sent")
	}
	if sawKey {
		t.Errorf("api_key query should not be sent for v4 token")
	}
}

func TestTMDBMissingAPIKey(t *testing.T) {
	s := NewTMDBSearcher(TMDBSearcherConfig{BaseURL: "http://127.0.0.1:1"})
	if _, err := s.Search(context.Background(), "x", 0, ""); err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("Search err = %v, want api_key error", err)
	}
	if _, err := s.SearchByIMDB(context.Background(), "tt123"); err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("SearchByIMDB err = %v, want api_key error", err)
	}
}

func TestTMDBDetailFallbackLang(t *testing.T) {
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/movie":
			writeJSON(w, map[string]any{"results": []map[string]any{
				{"id": 7, "title": "", "release_date": "1999-01-01"},
			}})
		case "/movie/7":
			switch r.URL.Query().Get("language") {
			case "zh-CN":
				writeJSON(w, map[string]any{"id": 7, "title": "", "overview": ""})
			case "en-US":
				writeJSON(w, map[string]any{"id": 7, "title": "Fallback Title", "overview": "en overview", "genres": []map[string]any{{"name": "Action"}}})
			default:
				t.Errorf("unexpected lang %q", r.URL.Query().Get("language"))
			}
		default:
			http.NotFound(w, r)
		}
	})
	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: "k", BaseURL: srv.URL})
	cands, err := s.Search(context.Background(), "q", 0, KindMovie)
	if err != nil || len(cands) != 1 {
		t.Fatalf("cands=%v err=%v", cands, err)
	}
	if cands[0].Title != "Fallback Title" || cands[0].Overview != "en overview" || len(cands[0].Genres) != 1 {
		t.Errorf("fallback not applied: %+v", cands[0])
	}
}

func TestTMDBHTTPError(t *testing.T) {
	srv := tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized token", http.StatusUnauthorized)
	})
	s := NewTMDBSearcher(TMDBSearcherConfig{APIKey: "k", BaseURL: srv.URL})
	_, err := s.Search(context.Background(), "q", 0, KindMovie)
	if err == nil {
		t.Fatal("want error on HTTP 401")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "unauthorized token") {
		t.Errorf("err = %v", err)
	}
}
