package capacity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pandanexus/internal/netdisk"
)

// 夸克配额适配器的共享节流/冷却/风控回调：冷却中不请求、调用前等节流、命中风控上报。
func TestQuarkQuotaThrottleCallbacks(t *testing.T) {
	ctx := context.Background()
	var hits int32
	body := `{"status":200,"code":0,"data":{"total_capacity":"2000","use_capacity":500}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	q := netdisk.NewQuark()
	q.Base = srv.URL

	var waited, reported int32
	a := &QuarkQuota{
		Client:      q,
		Cookie:      func(context.Context) string { return "c=1" },
		InCooldown:  func(context.Context) bool { return false },
		Wait:        func(context.Context) error { atomic.AddInt32(&waited, 1); return nil },
		OnRateLimit: func(context.Context, error) { atomic.AddInt32(&reported, 1) },
	}
	total, used, err := a.Quota(ctx)
	if err != nil || total != 2000 || used != 500 {
		t.Fatalf("total=%d used=%d err=%v", total, used, err)
	}
	if atomic.LoadInt32(&waited) != 1 || atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("应先等节流再请求一次: waited=%d hits=%d", waited, hits)
	}
	if atomic.LoadInt32(&reported) != 0 {
		t.Fatalf("成功不应上报风控: reported=%d", reported)
	}

	// 冷却中：一个请求都不发，也不等节流。
	atomic.StoreInt32(&waited, 0)
	a.InCooldown = func(context.Context) bool { return true }
	_, _, err = a.Quota(ctx)
	if err == nil || !strings.Contains(err.Error(), "风控冷却") {
		t.Fatalf("冷却中应报错跳过: %v", err)
	}
	if atomic.LoadInt32(&hits) != 1 || atomic.LoadInt32(&waited) != 0 {
		t.Fatalf("冷却中不应发请求/等节流: hits=%d waited=%d", hits, waited)
	}
}

// 命中夸克风控特征（429 / code 590075 / 操作频繁）→ 回调 OnRateLimit（升级冷却由 server 侧完成）。
func TestQuarkQuotaRateLimitReported(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 429", http.StatusTooManyRequests, `{"status":429,"code":0,"message":"too many"}`},
		{"业务码 590075", http.StatusOK, `{"status":500,"code":590075,"message":"操作频繁，请稍后再试"}`},
		{"风控关键字", http.StatusBadRequest, `{"status":400,"code":0,"message":"访问频繁，已触发风控"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			q := netdisk.NewQuark()
			q.Base = srv.URL

			var gotErr error
			a := &QuarkQuota{
				Client:      q,
				Cookie:      func(context.Context) string { return "c=1" },
				Wait:        func(context.Context) error { return nil },
				OnRateLimit: func(_ context.Context, err error) { gotErr = err },
			}
			if _, _, err := a.Quota(ctx); err == nil {
				t.Fatalf("应返回错误")
			}
			if gotErr == nil {
				t.Fatalf("命中风控特征应回调 OnRateLimit")
			}
		})
	}
}

// 凭据失效（code=31001）不算风控，不应上报。
func TestQuarkQuotaAuthInvalidNotRateLimit(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"请登录"}`))
	}))
	defer srv.Close()
	q := netdisk.NewQuark()
	q.Base = srv.URL

	reported := false
	a := &QuarkQuota{
		Client:      q,
		Cookie:      func(context.Context) string { return "c=1" },
		OnRateLimit: func(context.Context, error) { reported = true },
	}
	if _, _, err := a.Quota(ctx); err == nil {
		t.Fatalf("应返回错误")
	}
	if reported {
		t.Fatalf("凭据失效不应上报为风控")
	}
}
