package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeTMDB 起一个假的 TMDB 服务：返回固定详情与图片字节。
func fakeTMDB(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/157336", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") == "" && r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":157336,"title":"星际穿越","original_title":"Interstellar",
			"release_date":"2014-11-05","original_language":"en","overview":"A team travels through a wormhole.",
			"poster_path":"/poster.jpg","backdrop_path":"/fanart.jpg",
			"genres":[{"name":"科幻"},{"name":"冒险"}],
			"production_countries":[{"iso_3166_1":"US","name":"United States"}]
		}`))
	})
	mux.HandleFunc("/tv/1399", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":1399,"name":"权力的游戏","original_name":"Game of Thrones",
			"first_air_date":"2011-04-17","original_language":"en","overview":"NOBEL.",
			"poster_path":"/poster.jpg","backdrop_path":"/fanart.jpg","origin_country":["US"]
		}`))
	})
	mux.HandleFunc("/tv/1399/season/1/episode/3", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":3,"name":"王座上的铁匠","overview":"第三集简介","season_number":1,"episode_number":3}`))
	})
	mux.HandleFunc("/t/p/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "poster.jpg") {
			_, _ = w.Write([]byte("POSTER"))
			return
		}
		_, _ = w.Write([]byte("FANART"))
	})
	mux.HandleFunc("/configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"images":{"base_url":"http://image.tmdb.org/t/p/"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestTMDBScraperFetchesMovieWithImages(t *testing.T) {
	srv := fakeTMDB(t)
	s := NewTMDBScraper(TMDBConfig{
		APIKey:       "key",
		BaseURL:      srv.URL,
		ImageBaseURL: srv.URL + "/t/p",
	})
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if card.Title != "星际穿越" || card.OriginalTitle != "Interstellar" || card.Year != 2014 {
		t.Errorf("字段解析不对: %+v", card)
	}
	if len(card.Genres) != 2 || card.Genres[0] != "科幻" {
		t.Errorf("类型解析不对: %+v", card.Genres)
	}
	if string(card.Poster) != "POSTER" || string(card.Fanart) != "FANART" {
		t.Errorf("图片未下载: poster=%q fanart=%q", card.Poster, card.Fanart)
	}
	if s.Failures() != 0 {
		t.Errorf("成功后连续失败计数应清零，实际 %d", s.Failures())
	}
}

func TestTMDBScraperSeriesEpisode(t *testing.T) {
	srv := fakeTMDB(t)
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: srv.URL, ImageBaseURL: srv.URL + "/t/p"})
	card, err := s.Fetch(context.Background(), Query{TMDBID: 1399, Kind: "series", Season: 1, Episode: 3, Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if card.Title != "权力的游戏" || card.EpisodeTitle != "王座上的铁匠" {
		t.Errorf("剧集字段不对: %+v", card)
	}
	if card.Season != 1 || card.Episode != 3 {
		t.Errorf("季集号不对: %+v", card)
	}
}

func TestTMDBScraperNotFoundIsEmptyCard(t *testing.T) {
	srv := fakeTMDB(t)
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: srv.URL, ImageBaseURL: srv.URL + "/t/p"})
	card, err := s.Fetch(context.Background(), Query{TMDBID: 999999, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("404 应返回空卡片而非错误，得到 %v", err)
	}
	if card.Title != "" {
		t.Errorf("未命中应有空标题，得到 %q", card.Title)
	}
}

func TestTMDBScraperAuthErrorIsNotNetwork(t *testing.T) {
	srv := fakeTMDB(t)
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: srv.URL + "/movie/157336"})
	// /movie/157336/mock 未注册 → 404；这里改为直接命中鉴权失败路径：
	s2 := NewTMDBScraper(TMDBConfig{APIKey: "", BaseURL: srv.URL})
	_, err := s2.Fetch(context.Background(), Query{TMDBID: 1, Kind: "movie"})
	if err == nil || errors.Is(err, ErrNetwork) {
		t.Errorf("缺少 api_key 应报配置错误而非网络错误，得到 %v", err)
	}
	_ = s
}

func TestTMDBScraperNetworkFailureBecomesErrNetwork(t *testing.T) {
	// 指向一个已关闭的端口 → 传输失败；连续失败达阈值判定出网不可达。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: url, FailThreshold: 2})
	var lastErr error
	for i := 0; i < 2; i++ {
		_, lastErr = s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	}
	if !errors.Is(lastErr, ErrNetwork) {
		t.Errorf("连续失败达阈值应返回 ErrNetwork，得到 %v", lastErr)
	}
	if s.Failures() != 2 {
		t.Errorf("连续失败计数 = %d, want 2", s.Failures())
	}
}

func TestTMDBScraperProbeDetectsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: url, FailThreshold: 1})
	if err := s.Probe(context.Background()); !errors.Is(err, ErrNetwork) {
		t.Errorf("探测不可达应返回 ErrNetwork，得到 %v", err)
	}
}

func TestTMDBScraperProbeOK(t *testing.T) {
	srv := fakeTMDB(t)
	s := NewTMDBScraper(TMDBConfig{APIKey: "key", BaseURL: srv.URL})
	if err := s.Probe(context.Background()); err != nil {
		t.Errorf("探测应成功，得到 %v", err)
	}
}
