package transfer

import (
	"errors"
	"fmt"
	"testing"
)

type codeErr struct{ code int }

func (e codeErr) Error() string { return fmt.Sprintf("netdisk: 115 接口失败 code=%d", e.code) }
func (e codeErr) ErrCode() int  { return e.code }

// BR-2 §6：115 / 夸克风控信号（社区实测保守集合）不得被误判为普通失败或反过来。
func TestClassifyErrorRiskSignals(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		err    error
		want   string
	}{
		{"429_http", 429, "", nil, FailRateLimit},
		{"405_waf", 405, "", nil, FailRateLimit},
		{"418", 418, "", nil, FailRateLimit},
		{"code_590075", 0, `{"errno":590075,"error":"触发风控"}`, nil, FailRateLimit},
		{"code_770004", 0, `{"code":770004}`, nil, FailRateLimit},
		{"err_code_590075", 0, "", codeErr{590075}, FailRateLimit},
		{"body_频繁", 200, "操作频繁，请稍后再试", nil, FailRateLimit},
		{"err_text_http429", 0, "", errors.New("netdisk: 列目录 HTTP 429"), FailRateLimit},
		{"code_99", 0, `{"errno":99,"error":"请重新登录"}`, nil, FailAuthInvalid},
		{"code_990001", 0, "", codeErr{990001}, FailAuthInvalid},
		{"code_911_slider", 0, "", codeErr{911}, FailAuthInvalid},
		{"code_401", 0, `{"code":401}`, nil, FailAuthInvalid},
		{"401_http", 401, "", nil, FailAuthInvalid},
		{"403_plain_unknown", 403, "", nil, FailUnknown},
		{"403_auth_body", 403, "未登录", nil, FailAuthInvalid},
		{"code_50015", 0, "", codeErr{50015}, FailNotFound},
		{"409_conflict", 409, "", nil, FailConflict},
		{"plain_unknown", 500, "boom", nil, FailUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ClassifyError(tc.status, tc.body, tc.err)
			if f.Kind != tc.want {
				t.Fatalf("kind=%s want=%s (status=%d body=%q err=%v)", f.Kind, tc.want, tc.status, tc.body, tc.err)
			}
		})
	}
}

// Write 标记在 WithAccount / ClassifyError 之间保留：写操作失败不得被降级成可自动重试。
func TestMarkWritePreservedThroughWithAccount(t *testing.T) {
	err := WithAccount(MarkWrite(errors.New("boom")), "p115")
	f := ClassifyError(0, "", err)
	if !f.Write || f.Kind != FailUnknown || f.Account != "p115" {
		t.Fatalf("Write/Account 应保留: %+v", f)
	}
}

// 冷却阶梯：60s → 5m → 15m → 30m，超出封顶。
func TestCooldownFor(t *testing.T) {
	want := []int{0, 1, 2, 3, 4, 5}
	wantDur := []int{60, 60, 300, 900, 1800, 1800}
	for i, lvl := range want {
		got := int(CooldownFor(lvl).Seconds())
		if got != wantDur[i] {
			t.Fatalf("level=%d got=%ds want=%ds", lvl, got, wantDur[i])
		}
	}
}

// TestQuarkAdapterAbs 确认绝对中转路径不会被重复拼接（清理 /pandanexus-transfer 时曾拼成
// /pandanexus-transfer/pandanexus-transfer 导致清理失败）。
func TestQuarkAdapterAbs(t *testing.T) {
	a := &QuarkAdapter{TempDir: "/pandanexus-transfer"}
	cases := map[string]string{
		"/pandanexus-transfer":          "/pandanexus-transfer",
		"/pandanexus-transfer/x/y.gram": "/pandanexus-transfer/x/y.gram",
		"":                              "/pandanexus-transfer",
		"x/y.gram":                      "/pandanexus-transfer/x/y.gram",
		"/other/path":                   "/pandanexus-transfer/other/path",
	}
	for in, want := range cases {
		if got := a.abs(in); got != want {
			t.Fatalf("abs(%q)=%q want %q", in, got, want)
		}
	}
}
