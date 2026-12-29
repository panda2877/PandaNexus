package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeBaidu 是一个 httptest 假百度服务：按百度网页版公开接口形态返回固定包络。
// 真实接口形态需绑定百度 Cookie 后实测回填（见 baidu.go 顶部标注）。
type fakeBaidu struct {
	mu       sync.Mutex
	requests []string
	// 可注入的业务 errno（0 = 成功）；按路径选择。
	errnos map[string]int
	// 记录转存 / 删除收到的参数。
	transferPath string
	transferIDs  []int64
	deletePaths  []string
	srv          *httptest.Server
}

func newFakeBaidu(t *testing.T) *fakeBaidu {
	t.Helper()
	f := &fakeBaidu{errnos: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/share/verify", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("pwd") != "abcd" {
			writeJSON(w, map[string]any{"errno": -9})
			return
		}
		writeJSON(w, map[string]any{"errno": 0, "randsk": "RANDSK123"})
	})
	mux.HandleFunc("/share/list", func(w http.ResponseWriter, r *http.Request) {
		if errno := f.errno("/share/list"); errno != 0 {
			writeJSON(w, map[string]any{"errno": errno})
			return
		}
		if r.URL.Query().Get("dir") == "" {
			// root
			writeJSON(w, map[string]any{
				"errno": 0, "shareid": "SHARE1", "uk": "UK1",
				"list": []map[string]any{
					{"fs_id": 101, "path": "/剧集", "server_filename": "剧集", "size": 0, "isdir": 1},
					{"fs_id": 102, "path": "/说明.txt", "server_filename": "说明.txt", "size": 12, "isdir": 0},
				},
			})
			return
		}
		writeJSON(w, map[string]any{
			"errno": 0, "shareid": "SHARE1", "uk": "UK1",
			"list": []map[string]any{
				{"fs_id": 103, "path": "/剧集/E01.mkv", "server_filename": "E01.mkv", "size": 100, "isdir": 0},
			},
		})
	})
	mux.HandleFunc("/share/transfer", func(w http.ResponseWriter, r *http.Request) {
		if errno := f.errno("/share/transfer"); errno != 0 {
			writeJSON(w, map[string]any{"errno": errno})
			return
		}
		_ = r.ParseForm()
		f.mu.Lock()
		f.transferPath = r.FormValue("path")
		var ids []int64
		_ = json.Unmarshal([]byte(r.FormValue("fsidlist")), &ids)
		f.transferIDs = ids
		f.mu.Unlock()
		writeJSON(w, map[string]any{"errno": 0})
	})
	mux.HandleFunc("/api/gettemplatevariable", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"errno": 0, "result": map[string]any{"bdstoken": "BDTOKEN"}})
	})
	mux.HandleFunc("/api/create", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("path") == "/pandanexus-baidu-transfer/exists" {
			writeJSON(w, map[string]any{"errno": -8}) // 已存在
			return
		}
		writeJSON(w, map[string]any{"errno": 0})
	})
	mux.HandleFunc("/api/list", func(w http.ResponseWriter, r *http.Request) {
		if errno := f.errno("/api/list"); errno != 0 {
			writeJSON(w, map[string]any{"errno": errno})
			return
		}
		dir := r.URL.Query().Get("dir")
		switch dir {
		case "/":
			writeJSON(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 200, "path": "/pandanexus-baidu-transfer", "server_filename": "pandanexus-baidu-transfer", "size": 0, "isdir": 1},
			}})
		case "/pandanexus-baidu-transfer/":
			writeJSON(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 201, "path": "/pandanexus-baidu-transfer/说明.txt", "server_filename": "说明.txt", "size": 12, "isdir": 0},
				{"fs_id": 203, "path": "/pandanexus-baidu-transfer/剧集", "server_filename": "剧集", "size": 0, "isdir": 1},
			}})
		case "/pandanexus-baidu-transfer/剧集/":
			writeJSON(w, map[string]any{"errno": 0, "list": []map[string]any{
				{"fs_id": 202, "path": "/pandanexus-baidu-transfer/剧集/E01.mkv", "server_filename": "E01.mkv", "size": 100, "isdir": 0},
			}})
		default:
			writeJSON(w, map[string]any{"errno": 0, "list": []any{}})
		}
	})
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		if errno := f.errno("/api/download"); errno != 0 {
			writeJSON(w, map[string]any{"errno": errno})
			return
		}
		_ = r.ParseForm()
		writeJSON(w, map[string]any{"errno": 0, "dlink": []map[string]any{
			{"fs_id": 202, "dlink": "https://d.pcs.baidu.com/file/E01?token=1", "filename": "E01.mkv", "size": 100},
		}})
	})
	mux.HandleFunc("/api/filemanager", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.deletePaths = append(f.deletePaths, r.FormValue("filelist"))
		f.mu.Unlock()
		writeJSON(w, map[string]any{"errno": 0})
	})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBaidu) errno(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.errnos[path]
}

func (f *fakeBaidu) setErrno(path string, v int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errnos[path] = v
}

func (f *fakeBaidu) client() *Baidu {
	b := NewBaidu()
	b.Base = f.srv.URL
	b.HTTP = f.srv.Client()
	return b
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestBaiduShareID(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantSurl string
		wantPwd  string
		wantErr  bool
	}{
		{name: "s + pwd query", in: "https://pan.baidu.com/s/1abcDEF?pwd=1234", wantSurl: "1abcDEF", wantPwd: "1234"},
		{name: "s + password query", in: "https://pan.baidu.com/s/1abcDEF?password=ab12", wantSurl: "1abcDEF", wantPwd: "ab12"},
		{name: "share/init surl", in: "https://pan.baidu.com/share/init?surl=abcDEF", wantSurl: "1abcDEF"},
		{name: "share/init surl with pwd", in: "https://pan.baidu.com/share/init?surl=1abcDEF&pwd=xy9z", wantSurl: "1abcDEF", wantPwd: "xy9z"},
		{name: "eyun", in: "https://eyun.baidu.com/s/1eyunCode", wantSurl: "1eyunCode"},
		{name: "yuntu", in: "https://yuntu.baidu.com/s/1yuntuCode", wantSurl: "1yuntuCode"},
		{name: "text with 提取码", in: "链接: https://pan.baidu.com/s/1abcDEF 提取码: cd34 复制这段内容", wantSurl: "1abcDEF", wantPwd: "cd34"},
		{name: "text 提取码 fullwidth colon", in: "https://pan.baidu.com/s/1abcDEF 提取码：cd34", wantSurl: "1abcDEF", wantPwd: "cd34"},
		{name: "empty", in: "", wantErr: true},
		{name: "not baidu", in: "https://pan.quark.cn/s/abc", wantErr: true},
		{name: "baidu no share path", in: "https://pan.baidu.com/disk/home", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			surl, pwd, err := BaiduShareID(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got surl=%q pwd=%q", surl, pwd)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if surl != c.wantSurl || pwd != c.wantPwd {
				t.Fatalf("surl=%q pwd=%q, want %q %q", surl, pwd, c.wantSurl, c.wantPwd)
			}
		})
	}
}

func TestIsBaiduShare(t *testing.T) {
	for _, in := range []string{"https://pan.baidu.com/s/1x", "https://yun.baidu.com/s/1x", "https://eyun.baidu.com/s/1x", "文本 https://pan.baidu.com/s/1x"} {
		if !IsBaiduShare(in) {
			t.Errorf("IsBaiduShare(%q) = false, want true", in)
		}
	}
	for _, in := range []string{"https://pan.quark.cn/s/x", "https://115.com/s/x", "magnet:?xt=urn:btih:abc"} {
		if IsBaiduShare(in) {
			t.Errorf("IsBaiduShare(%q) = true, want false", in)
		}
	}
}

func TestBaiduShareVerifyAndList(t *testing.T) {
	f := newFakeBaidu(t)
	b := f.client()
	ctx := context.Background()

	// 提取码正确 → randsk
	randsk, err := b.ShareVerify(ctx, "BDUSS=test", "1abcDEF", "abcd")
	if err != nil {
		t.Fatalf("ShareVerify: %v", err)
	}
	if randsk != "RANDSK123" {
		t.Fatalf("randsk = %q", randsk)
	}
	// 提取码错误 → errno -9
	if _, err := b.ShareVerify(ctx, "BDUSS=test", "1abcDEF", "wrong"); err == nil {
		t.Fatalf("want errno -9 error")
	} else {
		var ae *ErrBaiduAPI
		if !errors.As(err, &ae) || ae.Errno != -9 {
			t.Fatalf("want ErrBaiduAPI -9, got %v", err)
		}
	}
	// 根列表：带回 shareid/uk 与目录/文件项
	files, meta, err := b.ShareList(ctx, "BDUSS=test", "1abcDEF", randsk, "", true)
	if err != nil {
		t.Fatalf("ShareList root: %v", err)
	}
	if meta.ShareID != "SHARE1" || meta.UK != "UK1" {
		t.Fatalf("meta = %+v", meta)
	}
	if len(files) != 2 || !files[0].IsDir || files[0].Name != "剧集" || files[1].Size != 12 {
		t.Fatalf("root files = %+v", files)
	}
	// 子目录
	sub, _, err := b.ShareList(ctx, "BDUSS=test", "1abcDEF", randsk, "/剧集", false)
	if err != nil {
		t.Fatalf("ShareList dir: %v", err)
	}
	if len(sub) != 1 || sub[0].Name != "E01.mkv" || sub[0].Size != 100 {
		t.Fatalf("sub files = %+v", sub)
	}
	// 转存：传根层 fsid 到目标目录
	if err := b.TransferShare(ctx, "BDUSS=test", randsk, "SHARE1", "UK1", "/pandanexus-baidu-transfer", []int64{101, 102}); err != nil {
		t.Fatalf("TransferShare: %v", err)
	}
	f.mu.Lock()
	if f.transferPath != "/pandanexus-baidu-transfer" || len(f.transferIDs) != 2 {
		t.Errorf("transfer args path=%q ids=%v", f.transferPath, f.transferIDs)
	}
	f.mu.Unlock()
}

func TestBaiduEnsureDirFindPathDownloadDelete(t *testing.T) {
	f := newFakeBaidu(t)
	b := f.client()
	ctx := context.Background()

	// EnsureDir：逐级建目录（已存在 errno -8 视为成功，幂等）
	if err := b.EnsureDir(ctx, "BDUSS=test", "/pandanexus-baidu-transfer/exists"); err != nil {
		t.Fatalf("EnsureDir exists: %v", err)
	}
	if err := b.EnsureDir(ctx, "BDUSS=test", "/pandanexus-baidu-transfer/剧集"); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}

	// FindPath：逐级解析到文件
	e, err := b.FindPath(ctx, "BDUSS=test", "/pandanexus-baidu-transfer/剧集/E01.mkv")
	if err != nil {
		t.Fatalf("FindPath: %v", err)
	}
	if e.FSID != 202 || e.IsDir {
		t.Fatalf("entry = %+v", e)
	}
	if _, err := b.FindPath(ctx, "BDUSS=test", "/pandanexus-baidu-transfer/nope"); err == nil {
		t.Fatalf("FindPath missing: want error")
	}

	// 取直链
	dl, err := b.DownloadURL(ctx, "BDUSS=test", 202)
	if err != nil {
		t.Fatalf("DownloadURL: %v", err)
	}
	if !strings.HasPrefix(dl.DownloadURL, "https://d.pcs.baidu.com/file/") || dl.Size != 100 {
		t.Fatalf("download = %+v", dl)
	}

	// 删除
	if err := b.DeleteFiles(ctx, "BDUSS=test", []string{"/pandanexus-baidu-transfer/剧集"}); err != nil {
		t.Fatalf("DeleteFiles: %v", err)
	}
	f.mu.Lock()
	if len(f.deletePaths) != 1 || !strings.Contains(f.deletePaths[0], "/pandanexus-baidu-transfer/剧集") {
		t.Errorf("delete args = %v", f.deletePaths)
	}
	f.mu.Unlock()
}

func TestBaiduErrnoClassification(t *testing.T) {
	f := newFakeBaidu(t)
	b := f.client()
	ctx := context.Background()

	// 未登录 errno -6 → BaiduAuthExpired
	f.setErrno("/share/list", -6)
	_, _, err := b.ShareList(ctx, "BDUSS=bad", "1abcDEF", "", "", true)
	if err == nil || !BaiduAuthExpired(err) {
		t.Fatalf("errno -6 should be auth expired, got %v", err)
	}
	var ae *ErrBaiduAPI
	if !errors.As(err, &ae) || ae.Errno != -6 {
		t.Fatalf("want ErrBaiduAPI -6, got %v", err)
	}

	// 风控 errno -62 / -70 保留业务码，错误文本含风控语义
	f.setErrno("/share/list", -62)
	_, _, err = b.ShareList(ctx, "BDUSS=test", "1abcDEF", "", "", true)
	if !errors.As(err, &ae) || ae.Errno != -62 || !strings.Contains(err.Error(), "风控") {
		t.Fatalf("errno -62: %v", err)
	}
	if BaiduAuthExpired(err) {
		t.Errorf("errno -62 must not be auth expired")
	}

	// 转存：目标已存在 errno 12
	f.setErrno("/share/transfer", 12)
	err = b.TransferShare(ctx, "BDUSS=test", "", "SHARE1", "UK1", "/dir", []int64{1})
	if !errors.As(err, &ae) || ae.Errno != 12 {
		t.Fatalf("errno 12: %v", err)
	}

	// HTTP 非 200 + 非 JSON 包络
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	_, err = b.ShareVerify(ctx, "BDUSS=test", "1abcDEF", "abcd")
	if err == nil {
		t.Fatalf("want HTTP 403 error")
	}
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("want ErrBaiduAPI status 403, got %v", err)
	}
}

func TestBaiduHTTP403WithErrnoBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"errno":-6,"errmsg":"not login"}`)
	}))
	defer srv.Close()
	b := NewBaidu()
	b.Base = srv.URL
	b.HTTP = srv.Client()
	_, _, err := b.ShareList(context.Background(), "BDUSS=bad", "1abcDEF", "", "", true)
	var ae *ErrBaiduAPI
	if !errors.As(err, &ae) || ae.Errno != -6 || ae.Status != http.StatusForbidden {
		t.Fatalf("want ErrBaiduAPI{-6,403}, got %v", err)
	}
	if !BaiduAuthExpired(err) {
		t.Errorf("errno -6 in 403 body should be auth expired")
	}
}

func TestBaiduVerifyFormAndQueryCompleteness(t *testing.T) {
	var gotForm url.Values
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.PostForm
		gotQuery = r.URL.Query()
		writeJSON(w, map[string]any{"errno": 0, "randsk": "R"})
	}))
	defer srv.Close()
	b := NewBaidu()
	b.Base = srv.URL
	b.HTTP = srv.Client()
	if _, err := b.ShareVerify(context.Background(), "BDUSS=t", "1abc", "abcd"); err != nil {
		t.Fatal(err)
	}
	if gotQuery.Get("surl") != "1abc" || gotQuery.Get("app_id") != "250528" || gotQuery.Get("web") != "1" {
		t.Errorf("query = %v", gotQuery)
	}
	if gotForm.Get("pwd") != "abcd" {
		t.Errorf("form = %v", gotForm)
	}
}
