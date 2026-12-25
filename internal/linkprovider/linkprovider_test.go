package linkprovider

import (
	"context"
	"errors"
	"testing"
	"time"

	"pandanexus/internal/strm"
)

func TestFakeProviderScripts(t *testing.T) {
	exp := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	fixed := "https://cdn.example.invalid/a?t=1"

	cases := []struct {
		name       string
		script     FakeScript
		wantURL    string
		wantExpire time.Time
		wantErr    bool
		wantKind   string
	}{
		{name: "固定 URL 无 expire", script: FakeScript{URL: fixed}, wantURL: fixed},
		{name: "带 expire 的 URL", script: FakeScript{URL: fixed, ExpireAt: exp}, wantURL: fixed, wantExpire: exp},
		{name: "401 鉴权失败", script: FakeScript{Status: 401}, wantErr: true, wantKind: strm.FailureLinkInvalid},
		{name: "403 直链失效", script: FakeScript{Status: 403}, wantErr: true, wantKind: strm.FailureLinkInvalid},
		{name: "404 资源删除", script: FakeScript{Status: 404}, wantErr: true, wantKind: strm.FailureResourceDeleted},
		{name: "410 资源删除", script: FakeScript{Status: 410}, wantErr: true, wantKind: strm.FailureResourceDeleted},
		{name: "500 归 unknown", script: FakeScript{Status: 500, Body: "oops"}, wantErr: true, wantKind: strm.FailureUnknown},
		{name: "超时归 unknown", script: FakeScript{Timeout: 5 * time.Millisecond}, wantErr: true, wantKind: strm.FailureUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewFake(FakeScript{URL: "https://cdn.example.invalid/default"})
			p.SetFile("f-1", tc.script)
			gotURL, gotExp, err := p.Fetch(context.Background(), "f-1")
			if tc.wantErr {
				if err == nil {
					t.Fatal("应返回错误")
				}
				if got := ClassifyError(err); got != tc.wantKind {
					t.Fatalf("classify=%q want=%q", got, tc.wantKind)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if gotURL != tc.wantURL {
					t.Fatalf("url=%q want=%q", gotURL, tc.wantURL)
				}
				if !gotExp.Equal(tc.wantExpire) {
					t.Fatalf("expire=%v want=%v", gotExp, tc.wantExpire)
				}
			}
			if p.Calls("f-1") != 1 {
				t.Fatalf("调用计数=%d want=1", p.Calls("f-1"))
			}
		})
	}
}

func TestFakeProviderDefaultAndCancel(t *testing.T) {
	p := NewFake(FakeScript{URL: "https://cdn.example.invalid/def"})
	u, _, err := p.Fetch(context.Background(), "未单独配置")
	if err != nil || u != "https://cdn.example.invalid/def" {
		t.Fatalf("默认剧本不符 u=%q err=%v", u, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := p.Fetch(ctx, "未单独配置"); err == nil {
		t.Fatal("已取消 ctx 应报错")
	}
}

func TestClassifyErrorNonFetchIsUnknown(t *testing.T) {
	if got := ClassifyError(errors.New("网络错误")); got != strm.FailureUnknown {
		t.Fatalf("非 FetchError 应归 unknown, got %q", got)
	}
	if got := ClassifyError(nil); got != "" {
		t.Fatalf("nil 应返回空串, got %q", got)
	}
	var fe *FetchError
	_ = errors.As(error(&FetchError{Status: 403}), &fe)
	if fe.Classify() != strm.FailureLinkInvalid {
		t.Fatalf("FetchError.Classify 不符: %q", fe.Classify())
	}
}
