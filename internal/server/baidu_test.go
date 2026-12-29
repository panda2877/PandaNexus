package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// 百度 Cookie 绑定入口（/netdisk 页，SSR 表单，参考夸克）。
func TestNetdiskBaiduCookieBindAndUnbind(t *testing.T) {
	s, _ := newTestServer(t)
	ck := s.testLoginCookie(t)

	get := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		r.AddCookie(ck)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		return rec
	}

	// 未绑定时页面有百度 Card 与绑定表单
	rec := get(http.MethodGet, "/netdisk", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("netdisk page code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "百度网盘") || !strings.Contains(body, `action="/netdisk/baidu/cookie"`) {
		t.Errorf("netdisk page missing baidu bind entry")
	}

	// 绑定
	rec = get(http.MethodPost, "/netdisk/baidu/cookie", "cookie="+url.QueryEscape("BDUSS=test_bduss; STOKEN=test_stoken"))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("bind code=%d body=%s", rec.Code, rec.Body.String())
	}
	if s.cred == nil {
		t.Fatalf("cred store nil")
	}
	got, err := s.cred.GetCookie(context.Background(), "baidu")
	if err != nil || got != "BDUSS=test_bduss; STOKEN=test_stoken" {
		t.Fatalf("stored baidu cookie = %q err=%v", got, err)
	}
	// 页面上显示已绑定
	rec = get(http.MethodGet, "/netdisk", "")
	if !strings.Contains(rec.Body.String(), "已绑定") || !strings.Contains(rec.Body.String(), `action="/netdisk/baidu/unbind"`) {
		t.Errorf("netdisk page should show baidu bound state")
	}

	// 解绑
	rec = get(http.MethodPost, "/netdisk/baidu/unbind", "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unbind code=%d", rec.Code)
	}
	if _, err := s.cred.GetCookie(context.Background(), "baidu"); err == nil {
		t.Errorf("baidu cookie should be removed after unbind")
	}
}

// 手动粘贴百度分享链接 → 创建百度→115 跨盘复制任务（复用现有 transfer 创建流程）。
func TestPasteBaiduCreatesCrossPanTask(t *testing.T) {
	s, _ := newTestServer(t)
	ck := s.testLoginCookie(t)
	payload, _ := json.Marshal(map[string]string{"raw": "链接: https://pan.baidu.com/s/1abcDEF?pwd=ab12 提取码: ab12"})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/paste", strings.NewReader(string(payload)))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("paste code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp pasteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Action != "submitted" || resp.PanType != "baidu" || resp.Landing != "transfer" {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.TaskID <= 0 || !strings.Contains(resp.Message, "百度→115 跨盘复制任务") {
		t.Errorf("resp message = %q, task_id=%d", resp.Message, resp.TaskID)
	}
	task, err := s.st.GetTransferTask(t.Context(), resp.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Kind != "baidu_crosspan" {
		t.Errorf("task kind = %q, want baidu_crosspan", task.Kind)
	}
	// 同一链接重复提交 → 幂等，不新建任务
	rec2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodPost, "/api/v1/paste", strings.NewReader(string(payload)))
	r2.Header.Set("Content-Type", "application/json")
	r2.AddCookie(ck)
	s.Handler().ServeHTTP(rec2, r2)
	var resp2 pasteResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if resp2.TaskID != resp.TaskID || resp2.Created {
		t.Errorf("重复提交应幂等同任务: %+v", resp2)
	}
}
