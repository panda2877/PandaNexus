package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/netdisk"
)

// fake115 模拟 115 的扫码与换 Cookie 接口。
func fake115(t *testing.T, confirmed *bool) (*httptest.Server, *httptest.Server) {
	t.Helper()
	qr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/token/"):
			_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"uid":"uid-1","time":1700000000,"sign":"sig-1","qrcode":"https://115.com/scan/dg-uid-1"}}`))
		case strings.Contains(r.URL.Path, "/status"):
			if *confirmed {
				_, _ = w.Write([]byte(`{"state":true}`))
			} else {
				_, _ = w.Write([]byte(`{"state":false,"code":90038,"message":"请扫描二维码"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	pass := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/login/qrcode/"):
			_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"cookie":{"UID":"uid-1_A1_abcdef","CID":"cid","SEID":"seid","KID":"kid"},"user_id":12345678}}`))
		case strings.Contains(r.URL.Path, "/check/sso"):
			// 实测语义：state=0 + data.user_id 为有效；state=1 为要求重新登录
			if strings.Contains(r.Header.Get("Cookie"), "UID=uid-1_A1_abcdef") {
				_, _ = w.Write([]byte(`{"state":0,"check_ssd":true,"data":{"user_id":12345678}}`))
			} else {
				_, _ = w.Write([]byte(`{"state":1,"code":40101032,"message":"请重新登录"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { qr.Close(); pass.Close() })
	return qr, pass
}

func TestNetdiskPageRenders(t *testing.T) {
	s, _ := newTestServer(t)
	ck := s.testLoginCookie(t)
	r := httptest.NewRequest(http.MethodGet, "/netdisk", nil)
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("netdisk page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "115 网盘") || !strings.Contains(body, "扫码绑定 115") {
		t.Fatalf("netdisk page missing expected content")
	}
}

func TestP115QRBindFlow(t *testing.T) {
	s, st := newTestServer(t)
	confirmed := false
	qrBase, passBase := fake115(t, &confirmed)
	s.p115 = &netdisk.P115{UA: netdisk.DefaultUA, HTTP: qrBase.Client(), QRBase: qrBase.URL, PassBase: passBase.URL}
	ck := s.testLoginCookie(t)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1) 申请二维码
	rec := do(http.MethodPost, "/netdisk/p115/qr", "app=alipaymini")
	if rec.Code != 200 {
		t.Fatalf("qr start code=%d body=%s", rec.Code, rec.Body.String())
	}
	var start struct {
		UID   string `json:"uid"`
		QRPNG string `json:"qr_png"`
		QRURL string `json:"qr_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatalf("bad qr json: %v", err)
	}
	if start.UID != "uid-1" || !strings.HasPrefix(start.QRPNG, "data:image/png;base64,") {
		t.Fatalf("unexpected qr start: %+v", start)
	}

	// 2) 未确认 → waiting（90038）
	rec = do(http.MethodGet, "/netdisk/p115/qr/status?uid="+start.UID, "")
	var st1 struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &st1)
	if st1.Status != "waiting" {
		t.Fatalf("want waiting, got %s (%s)", st1.Status, rec.Body.String())
	}

	// 3) 手机确认 → confirmed，且凭据加密入库，页面显示已绑定
	confirmed = true
	rec = do(http.MethodGet, "/netdisk/p115/qr/status?uid="+start.UID, "")
	var st2 struct {
		Status string `json:"status"`
		Bound  bool   `json:"bound"`
		User   string `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &st2)
	if st2.Status != "confirmed" || !st2.Bound || st2.User != "uid-1" {
		t.Fatalf("want confirmed bound, got %s body=%s", st2.Status, rec.Body.String())
	}
	cred, err := st.GetCredential(t.Context(), "p115")
	if err != nil {
		t.Fatalf("credential not stored: %v", err)
	}
	if strings.Contains(cred.Ciphertext, "uid-1_A1_abcdef") {
		t.Fatalf("credential stored in plaintext")
	}
	plain, err := s.cred.GetCookie(t.Context(), "p115")
	if err != nil || !strings.Contains(plain, "UID=uid-1_A1_abcdef") {
		t.Fatalf("decrypt cookie failed: %q %v", plain, err)
	}

	// 4) 页面显示已绑定
	r := httptest.NewRequest(http.MethodGet, "/netdisk", nil)
	r.AddCookie(ck)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if !strings.Contains(rec.Body.String(), "已绑定") || !strings.Contains(rec.Body.String(), "uid-1") {
		t.Fatalf("page should show bound + user")
	}

	// 5) 验活
	rec = do(http.MethodPost, "/netdisk/p115/check", "")
	var chk struct {
		Valid bool `json:"valid"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &chk)
	if !chk.Valid {
		t.Fatalf("check should be valid: %s", rec.Body.String())
	}

	// 6) 解绑 → 凭据删除，页面回到未绑定
	rec = do(http.MethodPost, "/netdisk/p115/unbind", "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unbind code=%d", rec.Code)
	}
	if _, err := st.GetCredential(t.Context(), "p115"); err == nil {
		t.Fatalf("credential should be deleted")
	}
}
