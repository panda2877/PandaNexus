package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestTMDBScraperClientTimeoutCountsAsNetworkFailure 回归：客户端自身超时（Client.Timeout）
// 属于出网不可达，必须计入连续失败并在达阈值时判 ErrNetwork——\n// 否则队列永远不挂起（2026-12-29 xibei16g 真机实测发现）。
func TestTMDBScraperClientTimeoutCountsAsNetworkFailure(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer slow.Close()
	s := NewTMDBScraper(TMDBConfig{
		APIKey:        "secret-key-value",
		BaseURL:       slow.URL,
		FailThreshold: 2,
		Client:        &http.Client{Timeout: 200 * time.Millisecond},
	})
	var lastErr error
	for i := 0; i < 2; i++ {
		_, lastErr = s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	}
	if !errors.Is(lastErr, ErrNetwork) {
		t.Fatalf("客户端超时达阈值应判 ErrNetwork，得到 %v", lastErr)
	}
	if s.Failures() != 2 {
		t.Errorf("连续失败计数 = %d, want 2", s.Failures())
	}
}

// TestTMDBScraperNeverLeaksAPIKey 回归：TMDB Key 出现在 URL 里，
// 若原样写进错误信息就会进日志/数据库/接口（BR-R5 凭据不进明文）。
func TestTMDBScraperNeverLeaksAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	const key = "SECRET-TMDB-KEY-0123456789"
	s := NewTMDBScraper(TMDBConfig{APIKey: key, BaseURL: url, FailThreshold: 1})
	_, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err == nil {
		t.Fatal("应当失败")
	}
	if strings.Contains(err.Error(), key) {
		t.Fatalf("错误信息泄漏了 TMDB Key: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("错误信息应含脱敏标记 ***，得到 %v", err)
	}
}
