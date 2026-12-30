package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestTransportFailureIsNetworkImmediately 传输级失败（连接被拒/DNS/超时）证据强，
// 第一次就要判出网不可达——否则上层（换节点自愈）不会及时介入。
func TestTransportFailureIsNetworkImmediately(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	s := NewTMDBScraper(TMDBConfig{APIKey: "k", BaseURL: deadURL, FailThreshold: 3})
	_, err := s.Fetch(context.Background(), Query{TMDBID: 1, Kind: "movie", Lang: LangZhCN})
	if !errors.Is(err, ErrNetwork) {
		t.Fatalf("传输失败应立即判 ErrNetwork，得到 %v", err)
	}
}

// TestHTTPFailureNeedsThreshold HTTP 级失败（5xx）按连续阈值判定，避免上游抖动就挂起。
func TestHTTPFailureNeedsThreshold(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	s := NewTMDBScraper(TMDBConfig{APIKey: "k", BaseURL: srv.URL, FailThreshold: 3})

	_, err1 := s.Fetch(context.Background(), Query{TMDBID: 1, Kind: "movie", Lang: LangZhCN})
	if errors.Is(err1, ErrNetwork) {
		t.Errorf("第 1 次 5xx 不应判 ErrNetwork：%v", err1)
	}
	_, err2 := s.Fetch(context.Background(), Query{TMDBID: 1, Kind: "movie", Lang: LangZhCN})
	if errors.Is(err2, ErrNetwork) {
		t.Errorf("第 2 次 5xx 不应判 ErrNetwork：%v", err2)
	}
	_, err3 := s.Fetch(context.Background(), Query{TMDBID: 1, Kind: "movie", Lang: LangZhCN})
	if !errors.Is(err3, ErrNetwork) {
		t.Errorf("连续第 3 次 5xx 应判 ErrNetwork：%v", err3)
	}
}
