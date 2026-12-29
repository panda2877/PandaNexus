package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/store"
)

// fakeBaiduSrv 是适配器单测用的 httptest 假百度服务（覆盖适配器用到的公开接口形态）。
// 真实接口形态需绑定百度 Cookie 后实测回填。
func fakeBaiduSrv(t *testing.T, errnos map[string]int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	shareList := func(w http.ResponseWriter, r *http.Request) {
		if e := errnos["/share/list"]; e != 0 {
			writeJSONB(w, map[string]any{"errno": e})
			return
		}
		if r.URL.Query().Get("dir") == "" {
			writeJSONB(w, map[string]any{"errno": 0, "shareid": "SH1", "uk": "UK1", "list": []map[string]any{
				{"fs_id": 501, "path": "/剧集", "server_filename": "剧集", "isdir": 1},
				{"fs_id": 502, "path": "/说明.txt", "server_filename": "说明.txt", "size": 12, "isdir": 0},
			}})
			return
		}
		writeJSONB(w, map[string]any{"errno": 0, "list": []map[string]any{
			{"fs_id": 503, "path": "/剧集/E01.mkv", "server_filename": "E01.mkv", "size": 100, "isdir": 0},
		}})
	}
	mux.HandleFunc("/share/verify", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("pwd") != "abcd" {
			writeJSONB(w, map[string]any{"errno": -9})
			return
		}
		writeJSONB(w, map[string]any{"errno": 0, "randsk": "RS1"})
	})
	mux.HandleFunc("/share/list", shareList)
	mux.HandleFunc("/share/transfer", func(w http.ResponseWriter, r *http.Request) {
		writeJSONB(w, map[string]any{"errno": errnos["/share/transfer"]})
	})
	mux.HandleFunc("/api/gettemplatevariable", func(w http.ResponseWriter, r *http.Request) {
		writeJSONB(w, map[string]any{"errno": 0, "result": map[string]any{"bdstoken": "BT"}})
	})
	mux.HandleFunc("/api/create", func(w http.ResponseWriter, r *http.Request) {
		writeJSONB(w, map[string]any{"errno": 0})
	})
	mux.HandleFunc("/api/list", func(w http.ResponseWriter, r *http.Request) {
		if e := errnos["/api/list"]; e != 0 {
			writeJSONB(w, map[string]any{"errno": e})
			return
		}
		switch r.URL.Query().Get("dir") {
		case "/":
			writeJSONB(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 601, "path": "/pandanexus-baidu-transfer", "server_filename": "pandanexus-baidu-transfer", "isdir": 1},
			}})
		case "/pandanexus-baidu-transfer/":
			writeJSONB(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 602, "path": "/pandanexus-baidu-transfer/说明.txt", "server_filename": "说明.txt", "size": 12, "isdir": 0},
				{"fs_id": 603, "path": "/pandanexus-baidu-transfer/剧集", "server_filename": "剧集", "isdir": 1},
			}})
		case "/pandanexus-baidu-transfer/剧集/":
			writeJSONB(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 604, "path": "/pandanexus-baidu-transfer/剧集/E01.mkv", "server_filename": "E01.mkv", "size": 100, "isdir": 0},
			}})
		default:
			writeJSONB(w, map[string]any{"errno": 0, "list": []any{}})
		}
	})
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		if e := errnos["/api/download"]; e != 0 {
			writeJSONB(w, map[string]any{"errno": e})
			return
		}
		writeJSONB(w, map[string]any{"errno": 0, "dlink": []map[string]any{
			{"fs_id": 604, "dlink": "https://d.pcs.baidu.com/file/E01?token=1", "filename": "E01.mkv", "size": 100},
		}})
	})
	mux.HandleFunc("/api/filemanager", func(w http.ResponseWriter, r *http.Request) {
		writeJSONB(w, map[string]any{"errno": 0})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeJSONB(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newBaiduTestAdapter(t *testing.T, srv *httptest.Server, cookie string) *BaiduAdapter {
	t.Helper()
	st := newTestStore(t)
	cred := newTestCred(t, st)
	if cookie != "" {
		if err := cred.SetCookie(context.Background(), "baidu", cookie); err != nil {
			t.Fatalf("set baidu cookie: %v", err)
		}
	}
	a := NewBaiduAdapter(cred, "/pandanexus-baidu-transfer")
	a.Client = netdisk.NewBaidu()
	a.Client.Base = srv.URL
	a.Client.HTTP = srv.Client()
	return a
}

func TestBaiduAdapterSaveShare(t *testing.T) {
	srv := fakeBaiduSrv(t, map[string]int{})
	a := newBaiduTestAdapter(t, srv, "BDUSS=testcookie")
	files, err := a.SaveShare(context.Background(), "https://pan.baidu.com/s/1abcDEF?pwd=abcd", "/pandanexus-baidu-transfer")
	if err != nil {
		t.Fatalf("SaveShare: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	if files[0].Path != "剧集/E01.mkv" || files[0].Size != 100 || files[1].Path != "说明.txt" || files[1].Size != 12 {
		t.Errorf("files = %+v", files)
	}
}

func TestBaiduAdapterSaveShareWrongPwd(t *testing.T) {
	srv := fakeBaiduSrv(t, map[string]int{})
	a := newBaiduTestAdapter(t, srv, "BDUSS=testcookie")
	_, err := a.SaveShare(context.Background(), "https://pan.baidu.com/s/1abcDEF?pwd=wrong", "/pandanexus-baidu-transfer")
	if err == nil {
		t.Fatalf("want errno -9 failure")
	}
	f := ClassifyError(0, "", err)
	if f.Kind != FailNotFound || f.Account != "baidu" {
		t.Errorf("failure = %+v", f)
	}
}

func TestBaiduAdapterCookieMissing(t *testing.T) {
	srv := fakeBaiduSrv(t, map[string]int{})
	a := newBaiduTestAdapter(t, srv, "") // 不设 baidu cookie
	_, err := a.SaveShare(context.Background(), "https://pan.baidu.com/s/1abcDEF?pwd=abcd", "/pandanexus-baidu-transfer")
	f := ClassifyError(0, "", err)
	if f.Kind != FailAuthInvalid || f.Account != "baidu" {
		t.Errorf("failure = %+v, want auth_invalid on baidu", f)
	}
}

func TestBaiduAdapterDownloadURLHeaders(t *testing.T) {
	srv := fakeBaiduSrv(t, map[string]int{})
	a := newBaiduTestAdapter(t, srv, "BDUSS=testcookie; STOKEN=st")
	link, err := a.DownloadURL(context.Background(), "剧集/E01.mkv")
	if err != nil {
		t.Fatalf("DownloadURL: %v", err)
	}
	if link.URL != "https://d.pcs.baidu.com/file/E01?token=1" {
		t.Errorf("url = %q", link.URL)
	}
	if !strings.Contains(link.Headers["Cookie"], "BDUSS=testcookie") {
		t.Errorf("cookie header = %q", link.Headers["Cookie"])
	}
	if link.Headers["User-Agent"] != netdisk.BaiduDefaultUA || link.Headers["Referer"] != "https://pan.baidu.com/" {
		t.Errorf("headers = %+v", link.Headers)
	}
}

func TestBaiduAdapterDeleteIdempotent(t *testing.T) {
	srv := fakeBaiduSrv(t, map[string]int{})
	a := newBaiduTestAdapter(t, srv, "BDUSS=testcookie")
	// 存在 → 调删除
	if err := a.Delete(context.Background(), "剧集"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// 不存在 → 视为成功（幂等）
	if err := a.Delete(context.Background(), "不存在的目录"); err != nil {
		t.Fatalf("Delete missing should be nil: %v", err)
	}
}

func TestBaiduAdapterRiskControl(t *testing.T) {
	// errno -62（需滑块）→ rate_limited，归属 baidu
	srv := fakeBaiduSrv(t, map[string]int{"/share/list": -62})
	a := newBaiduTestAdapter(t, srv, "BDUSS=testcookie")
	_, err := a.SaveShare(context.Background(), "https://pan.baidu.com/s/1abcDEF?pwd=abcd", "/pandanexus-baidu-transfer")
	f := ClassifyError(0, "", err)
	if f.Kind != FailRateLimit || f.Account != "baidu" {
		t.Errorf("errno -62 failure = %+v, want rate_limited on baidu", f)
	}

	// errno -6（未登录）→ auth_invalid
	srv2 := fakeBaiduSrv(t, map[string]int{"/api/list": -6})
	a2 := newBaiduTestAdapter(t, srv2, "BDUSS=bad")
	_, err = a2.DownloadURL(context.Background(), "说明.txt")
	f = ClassifyError(0, "", err)
	if f.Kind != FailAuthInvalid || f.Account != "baidu" {
		t.Errorf("errno -6 failure = %+v, want auth_invalid on baidu", f)
	}

	// 转存 errno 12（目标已存在）→ conflict → 任务 skipped
	srv3 := fakeBaiduSrv(t, map[string]int{"/share/transfer": 12})
	a3 := newBaiduTestAdapter(t, srv3, "BDUSS=testcookie")
	_, err = a3.SaveShare(context.Background(), "https://pan.baidu.com/s/1abcDEF?pwd=abcd", "/pandanexus-baidu-transfer")
	f = ClassifyError(0, "", err)
	if f.Kind != FailConflict || f.Account != "baidu" {
		t.Errorf("errno 12 failure = %+v, want conflict on baidu", f)
	}
}

// fakeBaiduAdapter 是服务层百度跨盘任务的假适配器（与 Quark 同接口）。
type fakeBaiduAdapter struct {
	files   []ShareFile
	deleted []string
	saves   int
	dlURL   string
	saveErr error
}

func (b *fakeBaiduAdapter) SaveShare(_ context.Context, _, _ string) ([]ShareFile, error) {
	if b.saveErr != nil {
		return nil, b.saveErr
	}
	b.saves++
	return b.files, nil
}
func (b *fakeBaiduAdapter) DownloadURL(_ context.Context, p string) (DownloadLink, error) {
	u := b.dlURL
	if u == "" {
		u = "https://d.pcs.baidu.com/" + p
	}
	return DownloadLink{URL: u, Headers: map[string]string{"Cookie": "BDUSS=test", "User-Agent": netdisk.BaiduDefaultUA}}, nil
}
func (b *fakeBaiduAdapter) Delete(_ context.Context, dir string) error {
	b.deleted = append(b.deleted, dir)
	return nil
}

func TestServiceBaiduCrossPan(t *testing.T) {
	st := newTestStore(t)
	cred := newTestCred(t, st)
	baidu := &fakeBaiduAdapter{files: []ShareFile{{Path: "剧集/E01.mkv", Size: 4}}}
	p := &fakeP115{}
	dl := sliceDownloader([]byte("DATA"))
	cfg := DefaultConfig()
	cfg.MinWriteInterval = time.Millisecond
	cfg.MinReadGap = time.Millisecond
	cfg.PartSize = 2
	cfg.BaiduTempDir = "/pandanexus-baidu-transfer"
	svc := NewServiceWithBaidu(st, p, nil, baidu, dl, cred, cfg)

	ctx := context.Background()
	// 百度链接（即使 kind 传 share，也要自动路由为 baidu_crosspan）
	task, created, err := svc.Submit(ctx, "https://pan.baidu.com/s/1abcDEF?pwd=abcd", "/待整理", "share")
	if err != nil || !created {
		t.Fatalf("Submit: %v created=%v", err, created)
	}
	if task.Kind != "baidu_crosspan" {
		t.Fatalf("kind = %q, want baidu_crosspan", task.Kind)
	}
	if baidu.saves != 0 {
		t.Fatalf("Submit 不应同步转存")
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	got, err := st.GetTransferTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.TransferDone {
		t.Fatalf("state = %s reason=%q raw=%q", got.State, got.FailureReason, got.RawError)
	}
	if baidu.saves != 1 {
		t.Errorf("baidu saves = %d, want 1", baidu.saves)
	}
	if len(baidu.deleted) != 1 || baidu.deleted[0] != "/pandanexus-baidu-transfer" {
		t.Errorf("清理的中转目录 = %v", baidu.deleted)
	}
	subs, _ := st.ListTransferSubtasks(ctx, task.ID)
	if len(subs) != 1 || subs[0].State != "done" {
		t.Fatalf("subs = %+v", subs)
	}
	if string(p.files["/待整理/剧集/E01.mkv"]) != "DATA" {
		t.Errorf("上传内容 = %q", string(p.files["/待整理/剧集/E01.mkv"]))
	}
}

func TestServiceBaiduCrossPanAuthInvalidBlocked(t *testing.T) {
	st := newTestStore(t)
	cred := newTestCred(t, st)
	// 百度凭据被标 auth_invalid → 百度跨盘任务应被阻塞跳过（不消耗重试次数）
	if err := cred.SetCookie(context.Background(), "baidu", "BDUSS=bad"); err != nil {
		t.Fatal(err)
	}
	if err := cred.SetStatus(context.Background(), "baidu", "auth_invalid"); err != nil {
		t.Fatal(err)
	}
	baidu := &fakeBaiduAdapter{files: []ShareFile{{Path: "a.txt", Size: 4}}}
	p := &fakeP115{}
	cfg := DefaultConfig()
	cfg.MinWriteInterval = time.Millisecond
	cfg.MinReadGap = time.Millisecond
	svc := NewServiceWithBaidu(st, p, nil, baidu, sliceDownloader([]byte("DATA")), cred, cfg)
	ctx := context.Background()
	task, _, err := svc.Submit(ctx, "https://pan.baidu.com/s/1xyz?pwd=ab12", "/待整理", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetTransferTask(ctx, task.ID)
	if got.State != store.TransferPending || got.Attempts != 0 {
		t.Fatalf("auth_invalid 百度账号任务应被阻塞跳过: state=%s attempts=%d", got.State, got.Attempts)
	}
	// 夸克任务不受百度凭据失效影响
	if accs := accountsFor("crosspan"); len(accs) != 2 || accs[0] != "quark" {
		t.Errorf("accountsFor(crosspan) = %v", accs)
	}
	if accs := accountsFor("baidu_crosspan"); len(accs) != 2 || accs[0] != "baidu" {
		t.Errorf("accountsFor(baidu_crosspan) = %v", accs)
	}
}

func TestBaiduErrMappingViaClassify(t *testing.T) {
	// 直接构造 ErrBaiduAPI 校验 baiduErr 的 classification（不经过 HTTP）。
	err := &netdisk.ErrBaiduAPI{Errno: -70, Message: "操作频繁", Status: 200}
	f := ClassifyError(0, "", err)
	if f.Kind != FailRateLimit {
		t.Errorf("errno -70 classify = %+v", f)
	}
	var ae *netdisk.ErrBaiduAPI
	if errors.As(fmt.Errorf("wrap: %w", err), &ae); ae.Errno != -70 {
		t.Errorf("unwrap failed")
	}
}
