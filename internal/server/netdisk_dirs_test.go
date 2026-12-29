// netdisk_dirs_test.go 115 目录纳管（LitePan/OpenList 模式）测试：
// 目录浏览 API（无凭据 / 过滤目录 / 冷却 / 共享 Pacer 节流）、/netdisk 选择器渲染、POST 落库与 slot 校验。
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/organize"
)

// fakeP115Web 模拟 115 webapi /files 列目录（netdisk.P115.ListDir 的请求口径）。
func fakeP115Web(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			http.NotFound(w, r)
			return
		}
		// 目录：乙目录 / 甲目录；文件：movie.mkv（应被过滤）
		_, _ = w.Write([]byte(`{"state":true,"data":[
			{"cid":"201","pid":"0","n":"b目录","fid":"0","s":0,"is_dir":true},
			{"cid":"202","pid":"0","n":"a目录","fid":"0","s":0,"is_dir":true},
			{"fid":"9001","cid":"0","pid":"0","n":"movie.mkv","s":"2048"}
		]}`))
	}))
}

// bindP115Test 给测试 server 绑定 115 凭据与 fake webapi 客户端。
func bindP115Test(t *testing.T, s *Server, web *httptest.Server) {
	t.Helper()
	if err := s.cred.SetCookie(context.Background(), "p115", "UID=uid-1_A1_abcdef; CID=cid; SEID=seid; KID=kid"); err != nil {
		t.Fatalf("set cookie: %v", err)
	}
	s.p115.WebBase = web.URL
	s.p115.HTTP = web.Client()
}

// locMsg 解出 303 回跳 Location 里的 msg 参数。
func locMsg(rec *httptest.ResponseRecorder) string {
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		return ""
	}
	return u.Query().Get("msg")
}

func TestP115DirsAPI_NoCredential(t *testing.T) {
	s, _ := newTestServer(t)
	ck := s.testLoginCookie(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/netdisk/p115/dirs?parent_cid=0", nil)
	req.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var out struct {
		State bool   `json:"state"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if out.State || !strings.Contains(out.Error, "未绑定 115 凭据") {
		t.Fatalf("out = %+v, want state=false error=未绑定 115 凭据", out)
	}
}

func TestP115DirsAPI_ListsDirsSorted(t *testing.T) {
	s, _ := newTestServer(t)
	web := fakeP115Web(t)
	t.Cleanup(web.Close)
	bindP115Test(t, s, web)
	ck := s.testLoginCookie(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/netdisk/p115/dirs?parent_cid=0", nil)
	req.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		State bool   `json:"state"`
		CID   string `json:"cid"`
		Items []struct {
			CID         string `json:"cid"`
			Name        string `json:"name"`
			HasChildren bool   `json:"has_children"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if !out.State || out.CID != "0" || len(out.Items) != 2 {
		t.Fatalf("out = %+v, want state=true cid=0 items=2", out)
	}
	// name 升序：a目录 < b目录；文件 movie.mkv 被过滤
	if out.Items[0].Name != "a目录" || out.Items[1].Name != "b目录" {
		t.Fatalf("items = %v, want sorted dirs", out.Items)
	}
	if out.Items[0].CID != "202" || !out.Items[0].HasChildren {
		t.Fatalf("item0 = %+v", out.Items[0])
	}
}

func TestP115DirsAPI_Cooling(t *testing.T) {
	s, st := newTestServer(t)
	_ = st.SetAccountCooldown(context.Background(), "p115", 1, time.Now().Add(5*time.Minute))
	ck := s.testLoginCookie(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/netdisk/p115/dirs", nil)
	req.AddCookie(ck)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var out struct {
		State bool   `json:"state"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.State || !strings.Contains(out.Error, organize.ErrP115Cooling.Error()) {
		t.Fatalf("out = %+v, want state=false error=%q", out, organize.ErrP115Cooling.Error())
	}
}

func TestP115DirsAPI_SharedPacerThrottle(t *testing.T) {
	s, _ := newTestServer(t)
	web := fakeP115Web(t)
	t.Cleanup(web.Close)
	bindP115Test(t, s, web)
	ck := s.testLoginCookie(t)

	// 注入共享 Pacer：读间隔 1h、Sleep 记录不真等 —— 断言 API 与 mover 用的是同一实例且节流生效。
	var sleeps []time.Duration
	now := time.Unix(1_700_000_000, 0)
	pacer := organize.NewPacer(organize.PacerConfig{
		MinReadGap: time.Hour,
		Now:        func() time.Time { return now },
		Sleep:      func(ctx context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
	})
	s.p115PacerMu.Lock()
	s.p115PacerInst = pacer
	s.p115PacerMu.Unlock()
	if s.p115Pacer() != pacer {
		t.Fatal("p115Pacer() should return the injected shared instance")
	}

	do := func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/netdisk/p115/dirs", nil)
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("code = %d", rec.Code)
		}
	}
	do() // 首次：不等待
	do() // 第二次：应经过 Pacer 等待
	if len(sleeps) != 1 || sleeps[0] < 50*time.Minute {
		t.Fatalf("sleeps = %v, want one ~1h wait via shared pacer", sleeps)
	}
}

func TestP115DirPick_PostAndPageRender(t *testing.T) {
	s, st := newTestServer(t)
	ck := s.testLoginCookie(t)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 无效 slot → 303 回 /netdisk?msg=保存失败
	rec := do(http.MethodPost, "/netdisk/p115/dir", "slot=bogus&cid=201&path=/x")
	if rec.Code != http.StatusSeeOther || !strings.Contains(locMsg(rec), "保存失败") {
		t.Fatalf("bogus slot: code=%d location=%s", rec.Code, rec.Header().Get("Location"))
	}

	// 合法 slot 落库
	rec = do(http.MethodPost, "/netdisk/p115/dir", "slot=inbox&cid=201&path=/根目录/媒体库")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("valid slot: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(locMsg(rec), "待整理目录已更新") {
		t.Fatalf("location = %s", rec.Header().Get("Location"))
	}
	cid, path, ok := s.p115DirSetting(context.Background(), p115SlotInbox)
	if !ok || cid != "201" || path != "/根目录/媒体库" {
		t.Fatalf("setting = %s %s %v", cid, path, ok)
	}
	// app_setting 表里确实是 JSON 值
	raw, err := st.GetSetting(context.Background(), "netdisk.p115.dir.inbox")
	if err != nil || !strings.Contains(raw, `"cid":"201"`) {
		t.Fatalf("app_setting raw = %q err=%v", raw, err)
	}

	// /netdisk 页渲染：目录选择区块 + 已选值 + 兜底
	rec = do(http.MethodGet, "/netdisk?msg="+url.QueryEscape("待整理目录已更新: /根目录/媒体库"), "")
	if rec.Code != 200 {
		t.Fatalf("netdisk page code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"115 目录选择", "云下载目录", "待整理目录", "已整理目录", "/根目录/媒体库", "待整理目录已更新", "config 兜底"} {
		if !strings.Contains(body, want) {
			t.Fatalf("netdisk page missing %q", want)
		}
	}
}

func TestP115DirSetting_FallbackOrder(t *testing.T) {
	s, _ := newTestServer(t)
	ctx := context.Background()
	// 未设置：p115DownloadCID 走 config 兜底；inboxCID 同；libraryCID 空
	if got := s.p115DownloadCID(ctx); got != "0" {
		t.Fatalf("download cid = %q, want config default 0", got)
	}
	if got := s.p115InboxCID(ctx); got != "" {
		t.Fatalf("inbox cid = %q, want empty (config 0 → 未配置)", got)
	}
	if got := s.p115LibraryCID(ctx); got != "" {
		t.Fatalf("library cid = %q, want empty", got)
	}
	// 设置 inbox 后：app_setting 优先
	if err := s.p115SetDirSetting(ctx, p115SlotInbox, "777", "/媒体库"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if got := s.p115InboxCID(ctx); got != "777" {
		t.Fatalf("inbox cid = %q, want 777 (app_setting 优先)", got)
	}
	if _, err := s.st.GetSetting(ctx, "netdisk.p115.dir.inbox"); err != nil {
		t.Fatalf("setting missing: %v", err)
	}
}
