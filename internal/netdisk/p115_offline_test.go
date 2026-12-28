package netdisk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func withOfflineServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() {
		SetOfflineBaseURL("")
		srv.Close()
	})
	return srv
}

func TestOfflineAddURLSuccessAndErrors(t *testing.T) {
	var mu sync.Mutex
	var gotForm string
	var gotCookie string
	mode := "ok"
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/offline/add_task_urls" || r.Method != "POST" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		mu.Lock()
		gotForm = r.Form.Get("urls")
		gotCookie = r.Header.Get("Cookie")
		m := mode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "ok":
			_, _ = w.Write([]byte(`{"state":true,"errno":0,"data":{"task_id":"task-1"}}`))
		case "cap":
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"error":"容量超限，空间不足"}`))
		case "dup":
			_, _ = w.Write([]byte(`{"state":false,"errno":912,"error":"任务已存在"}`))
		case "censor":
			_, _ = w.Write([]byte(`{"state":false,"errno":913,"error":"资源审核不通过，已被和谐"}`))
		case "param":
			_, _ = w.Write([]byte(`{"state":false,"errno":914,"error":"参数错误"}`))
		}
	}))

	p := NewP115()
	id, err := p.OfflineAddURL(context.Background(), "UID=1;CID=2", "magnet:?xt=urn:btih:abc")
	if err != nil || id != "task-1" {
		t.Fatalf("提交失败 id=%q err=%v", id, err)
	}
	mu.Lock()
	if gotForm != "magnet:?xt=urn:btih:abc" || !strings.Contains(gotCookie, "UID=1") {
		t.Fatalf("请求表单/Cookie 不符 form=%q cookie=%q", gotForm, gotCookie)
	}
	mu.Unlock()

	cases := []struct{ mode, want string }{
		{"cap", "容量超限"},
		{"dup", "任务已存在"},
		{"censor", "审核"},
		{"param", "参数错误"},
	}
	for _, c := range cases {
		mu.Lock()
		mode = c.mode
		mu.Unlock()
		if _, err := p.OfflineAddURL(context.Background(), "c", "magnet:?xt=x"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("mode=%s 期望错误包含 %q，得到 %v", c.mode, c.want, err)
		}
	}
	if _, err := p.OfflineAddURL(context.Background(), "c", "  "); err == nil {
		t.Fatal("空链接应报错")
	}
}

func TestOfflineAddTorrentMultipart(t *testing.T) {
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/offline/add_task_torrent" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart 解析失败: %v", err)
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Errorf("缺少 file 字段: %v", err)
		} else {
			defer f.Close()
			b, _ := io.ReadAll(f)
			if string(b) != "d8:announce..." || !strings.HasSuffix(hdr.Filename, ".torrent") {
				t.Errorf("种子内容/文件名不符 %q %q", string(b), hdr.Filename)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"data":[{"task_id":"tor-9"}]}`))
	}))
	p := NewP115()
	id, err := p.OfflineAddTorrent(context.Background(), "c", []byte("d8:announce..."), "movie")
	if err != nil || id != "tor-9" {
		t.Fatalf("上传种子失败 id=%q err=%v", id, err)
	}
	if _, err := p.OfflineAddTorrent(context.Background(), "c", nil, "x"); err == nil {
		t.Fatal("空种子应报错")
	}
}

func TestOfflineListStates(t *testing.T) {
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/offline/get_list" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		payload := map[string]any{
			"state": true,
			"data": map[string]any{
				"tasks": []map[string]any{
					{"task_id": "1", "name": "A", "status": 2, "percent": 100},
					{"task_id": "2", "name": "B", "status": 1, "percent": 50},
					{"task_id": "3", "name": "C", "status": -1, "errmsg": "资源不可离线"},
					{"task_id": "4", "name": "D", "status": 0, "size": 123},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	p := NewP115()
	tasks, err := p.OfflineList(context.Background(), "c")
	if err != nil || len(tasks) != 4 {
		t.Fatalf("列表失败 len=%d err=%v", len(tasks), err)
	}
	states := []string{tasks[0].State, tasks[1].State, tasks[2].State, tasks[3].State}
	want := []string{"done", "running", "failed", "pending"}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("状态映射不符 got=%v want=%v", states, want)
		}
	}
	if tasks[2].Err == "" || tasks[0].Size != "" || tasks[3].Size != "123" {
		t.Fatalf("字段解析不符: %+v", tasks)
	}
}

func TestOfflineListError(t *testing.T) {
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"请登录"}`))
	}))
	if _, err := NewP115().OfflineList(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "未登录") {
		t.Fatalf("期望登录失效错误，得到 %v", err)
	}
}
