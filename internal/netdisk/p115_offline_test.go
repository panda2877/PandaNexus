package netdisk

import (
	"context"
	"encoding/json"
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
	var gotURL, gotPathID, gotCookie, gotAC string
	mode := "ok"
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web/lixian/" || r.Method != "POST" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		mu.Lock()
		gotURL = r.Form.Get("url")
		gotPathID = r.Form.Get("wp_path_id")
		gotCookie = r.Header.Get("Cookie")
		gotAC = r.URL.Query().Get("ac")
		m := mode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "ok":
			_, _ = w.Write([]byte(`{"state":true,"errno":0,"errtype":"","errcode":0,"info_hash":"89e33e8eac2caf3272abd1f6ec0c483bcf63fdd3","url":"magnet:?xt=urn:btih:abc"}`))
		case "cap":
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"errcode":911,"error":"容量超限，空间不足"}`))
		case "dup":
			_, _ = w.Write([]byte(`{"state":false,"errno":912,"error":"任务已存在"}`))
		case "censor":
			_, _ = w.Write([]byte(`{"state":false,"errno":913,"error":"资源审核不通过，已被和谐"}`))
		case "param":
			_, _ = w.Write([]byte(`{"state":false,"error_msg":"错误的链接","errno":0,"errtype":"err","errcode":10004,"url":"invalid"}`))
		}
	}))

	p := NewP115()
	id, err := p.OfflineAddURL(context.Background(), "UID=1;CID=2", "magnet:?xt=urn:btih:abc")
	if err != nil || id != "89e33e8eac2caf3272abd1f6ec0c483bcf63fdd3" {
		t.Fatalf("提交失败 id=%q err=%v", id, err)
	}
	mu.Lock()
	if gotURL != "magnet:?xt=urn:btih:abc" || gotPathID != "0" || gotAC != "add_task_url" || !strings.Contains(gotCookie, "UID=1") {
		t.Fatalf("请求表单/Cookie 不符 url=%q path=%q ac=%q cookie=%q", gotURL, gotPathID, gotAC, gotCookie)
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

func TestOfflineAddTorrentUnsupportedExplicit(t *testing.T) {
	called := false
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	p := NewP115()
	if _, err := p.OfflineAddTorrent(context.Background(), "c", []byte("d8:announce..."), "movie"); err == nil || !strings.Contains(err.Error(), ".torrent") {
		t.Fatalf("上传种子应明确报错，得到 %v", err)
	}
	if called {
		t.Fatal("不支持的上传接口不应发请求")
	}
}

func TestOfflineListStatesAndPagination(t *testing.T) {
	var pages []string
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web/lixian/" || r.URL.Query().Get("ac") != "task_lists" || r.URL.Query().Get("ct") != "lixian" {
			t.Errorf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		pages = append(pages, r.URL.Query().Get("page"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			// 真实响应：顶层带 tasks[]，不是 data 包裹
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1, "page_count": 2, "page_row": 2, "page_size": 2, "count": 4, "quota": 1500, "total": 1500,
				"state": true, "errcode": 0,
				"tasks": []map[string]any{
					{"info_hash": "h1", "name": "A", "status": 2, "percentDone": 100, "size": 8304902855, "display_status": "finished", "status_text": "下载成功"},
					{"info_hash": "h2", "name": "B", "status": 1, "percentDone": 50, "size": 123, "display_status": "downloading", "status_text": "下载中"},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"page":2,"page_count":2,"state":true,"errcode":0,"tasks":[
			{"info_hash":"h3","name":"C","status":-1,"percentDone":0,"errmsg":"资源不可离线"},
			{"info_hash":"h4","name":"D","status":1,"percentDone":0,"display_status":"waiting","status_text":"等待中"}
		]}`))
	}))
	p := NewP115()
	tasks, err := p.OfflineList(context.Background(), "c")
	if err != nil || len(tasks) != 4 {
		t.Fatalf("列表失败 len=%d err=%v", len(tasks), err)
	}
	if strings.Join(pages, ",") != "1,2" {
		t.Fatalf("分页未拉全: %v", pages)
	}
	states := []string{tasks[0].State, tasks[1].State, tasks[2].State, tasks[3].State}
	want := []string{"done", "running", "failed", "pending"}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("状态映射不符 got=%v want=%v", states, want)
		}
	}
	if tasks[2].Err == "" || tasks[0].Size != "8304902855" || tasks[0].Percent != 100 || tasks[1].Percent != 50 {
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

func TestOfflineAddURLPathIDFromConfig(t *testing.T) {
	var mu sync.Mutex
	var gotPathID string
	withOfflineServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		gotPathID = r.Form.Get("wp_path_id")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"info_hash":"h-path"}`))
	}))

	p := NewP115()
	// 配置了待整理目录 cid（netdisk.p115_organize_cid）
	p.SetOfflinePathID(" 1234567890 ")
	if _, err := p.OfflineAddURL(context.Background(), "c", "magnet:?xt=urn:btih:abc"); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	mu.Lock()
	got := gotPathID
	mu.Unlock()
	if got != "1234567890" {
		t.Fatalf("wp_path_id 应来自配置，得到 %q", got)
	}
	// 清空后回退默认 "0"
	p.SetOfflinePathID("")
	if _, err := p.OfflineAddURL(context.Background(), "c", "magnet:?xt=urn:btih:abc"); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	mu.Lock()
	got = gotPathID
	mu.Unlock()
	if got != "0" {
		t.Fatalf("未配置应回退 0，得到 %q", got)
	}
}
