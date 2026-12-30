package netdisk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestP115Space(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		status    int
		body      string
		wantErr   bool
		rateLimit bool
		wantTotal int64
		wantUsed  int64
	}{
		{"成功（数字字符串混合，data 嵌套）", 200, `{"state":true,"errno":0,"data":{"total_capacity":"1099511627776","used_capacity":109951162777}}`, false, false, 1099511627776, 109951162777},
		{"成功（扁平字段）", 200, `{"state":true,"code":0,"data":{"total":1000,"used":400}}`, false, false, 1000, 400},
		{"缺字段→error", 200, `{"state":true,"data":{"foo":1}}`, true, false, 0, 0},
		{"认证失效 code=99→error", 200, `{"state":false,"errno":99,"error":"请重新登录"}`, true, false, 0, 0},
		{"风控关键字→rate limit", 200, `{"state":false,"errno":590075,"error":"操作频繁稍后再试"}`, true, true, 0, 0},
		{"HTTP 429→rate limit", 429, `{"error":"too many"}`, true, true, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotCookie, gotUA string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotCookie, gotUA = r.URL.Path, r.Header.Get("Cookie"), r.Header.Get("User-Agent")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p := NewP115()
			p.WebBase = srv.URL
			info, err := p.Space(ctx, "UID=1;CID=2")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.rateLimit && !errors.Is(err, ErrP115RateLimited) {
				t.Fatalf("应识别为风控限流: %v", err)
			}
			if !tc.wantErr {
				if info.Total != tc.wantTotal || info.Used != tc.wantUsed {
					t.Fatalf("total/used=%d/%d want %d/%d", info.Total, info.Used, tc.wantTotal, tc.wantUsed)
				}
				if gotPath != "/user/space" || gotCookie != "UID=1;CID=2" || gotUA != DefaultUA {
					t.Fatalf("请求不符: path=%q cookie=%q ua=%q", gotPath, gotCookie, gotUA)
				}
			}
		})
	}
}

func TestQuarkQuota(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		body      string
		wantErr   bool
		authErr   bool
		wantTotal int64
		wantUsed  int64
	}{
		{"成功（total_capacity/use_capacity）", `{"status":200,"code":0,"data":{"total_capacity":"2000","use_capacity":500}}`, false, false, 2000, 500},
		{"成功（嵌套 space）", `{"status":200,"code":0,"data":{"space":{"total":800,"used":200}}}`, false, false, 800, 200},
		{"缺字段→error", `{"status":200,"code":0,"data":{"member":true}}`, true, false, 0, 0},
		{"认证失效 code=31001", `{"status":401,"code":31001,"message":"请登录"}`, true, true, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotCookie string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotCookie = r.URL.Path, r.Header.Get("Cookie")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			q := NewQuark()
			q.Base = srv.URL
			total, used, err := q.Quota(ctx, "kps=xyz")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.authErr && !QuarkAuthExpired(err) {
				t.Fatalf("应识别为认证失效: %v", err)
			}
			if !tc.wantErr {
				if total != tc.wantTotal || used != tc.wantUsed {
					t.Fatalf("total/used=%d/%d want %d/%d", total, used, tc.wantTotal, tc.wantUsed)
				}
				if gotPath != "/member" || gotCookie != "kps=xyz" {
					t.Fatalf("请求不符: path=%q cookie=%q", gotPath, gotCookie)
				}
			}
		})
	}
}
