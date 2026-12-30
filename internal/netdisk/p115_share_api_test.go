package netdisk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newShareServer 起一个 fake 115 webapi（share/snap、share/receive、rb/delete、files/add、files）。
func newShareServer(t *testing.T, h http.HandlerFunc) *P115 {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := p115WebBase
	p115WebBase = srv.URL
	t.Cleanup(func() { p115WebBase = old })
	oldDelay := p115BusyRetryDelay
	p115BusyRetryDelay = time.Millisecond
	t.Cleanup(func() { p115BusyRetryDelay = oldDelay })
	p := NewP115()
	p.HTTP = srv.Client()
	return p
}

func TestShareSnapParsesEntries(t *testing.T) {
	var gotPath, gotShare, gotPwd, gotCID, gotOffset string
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		q := r.URL.Query()
		gotShare, gotPwd, gotCID, gotOffset = q.Get("share_code"), q.Get("receive_code"), q.Get("cid"), q.Get("offset")
		if r.Header.Get("X-Requested-With") == "" || r.Header.Get("Cookie") == "" {
			t.Errorf("缺少必需请求头: xrw=%q cookie=%q", r.Header.Get("X-Requested-With"), r.Header.Get("Cookie"))
		}
		w.Write([]byte(`{"state":true,"error":"","errno":"","data":{"list":[
			{"fid":"1001","cid":"0","n":"电影.mkv","s":"1048576","fc":"1"},
			{"cid":"3001","pid":"0","n":"目录A","fc":0},
			{"fid":"0","cid":"3002","n":"目录B","fc":0}
		]}}`))
	})
	link := ShareLink{ShareCode: "sw3abc", ReceiveCode: "q1w2"}
	entries, err := p.ShareSnap(context.Background(), "UID=1", link, "", 0, 0)
	if err != nil {
		t.Fatalf("ShareSnap 失败: %v", err)
	}
	if gotPath != "/share/snap" || gotShare != "sw3abc" || gotPwd != "q1w2" || gotCID != "0" || gotOffset != "0" {
		t.Fatalf("请求参数不对: path=%s share=%s pwd=%s cid=%s offset=%s", gotPath, gotShare, gotPwd, gotCID, gotOffset)
	}
	if len(entries) != 3 {
		t.Fatalf("应解析出 3 项，得到 %d: %+v", len(entries), entries)
	}
	if entries[0].ID != "1001" || entries[0].IsDir || entries[0].Size != 1048576 || entries[0].Name != "电影.mkv" || entries[0].ParentCID != "0" {
		t.Fatalf("文件项解析不对: %+v", entries[0])
	}
	if entries[1].ID != "3001" || !entries[1].IsDir {
		t.Fatalf("目录项（无 fid）应以 cid 作归一化 ID: %+v", entries[1])
	}
	if entries[2].ID != "3002" || !entries[2].IsDir {
		t.Fatalf("目录项（fid=0）应以 cid 作归一化 ID: %+v", entries[2])
	}
}

func TestShareSnapErrorEnvelope(t *testing.T) {
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":false,"error":"访问码错误","errno":"4100019"}`))
	})
	_, err := p.ShareSnap(context.Background(), "UID=1", ShareLink{ShareCode: "s"}, "0", 0, 0)
	if err == nil {
		t.Fatal("state=false + errno 应报错")
	}
	var api *ErrP115API
	if !asAPIErr(err, &api) || api.Code != 4100019 {
		t.Fatalf("应保留业务错误码: %v", err)
	}
	// state=true 但 errno 非 0 也算失败
	p2 := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":true,"error":"","errno":"990009"}`))
	})
	_, err = p2.ShareSnap(context.Background(), "UID=1", ShareLink{ShareCode: "s"}, "0", 0, 0)
	if err == nil || !isBusyErr(err) {
		t.Fatalf("errno=990009 应被识别为忙碌错误: %v", err)
	}
}

func TestShareListAllPagination(t *testing.T) {
	item := `{"fid":"1","cid":"0","n":"f%d","s":1,"fc":"1"}`
	page := func(indices ...int) string {
		parts := make([]string, 0, len(indices))
		for _, i := range indices {
			parts = append(parts, strings.Replace(item, "%d", itoa(i), 1))
		}
		return `{"state":true,"data":{"list":[` + strings.Join(parts, ",") + `]}}`
	}
	var calls int32
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			// 第一页正好满页（shareListLimit 条）
			idx := make([]int, shareListLimit)
			for i := range idx {
				idx[i] = i
			}
			w.Write([]byte(page(idx...)))
			return
		}
		if r.URL.Query().Get("offset") != itoa(shareListLimit) {
			t.Errorf("第二页 offset 应为 %d，得到 %q", shareListLimit, r.URL.Query().Get("offset"))
		}
		w.Write([]byte(page(1000, 1001))) // 短页 → 终止
	})
	all, err := p.ShareListAll(context.Background(), "UID=1", ShareLink{ShareCode: "s"}, "0")
	if err != nil {
		t.Fatalf("ShareListAll 失败: %v", err)
	}
	if len(all) != shareListLimit+2 || all[shareListLimit].Name != "f1000" {
		t.Fatalf("分页合并结果不对: len=%d last=%+v", len(all), all[len(all)-1])
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("应翻 2 页，实际请求 %d 次", calls)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestShareReceiveFormAndBusyRetry(t *testing.T) {
	var calls int32
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/share/receive" || r.Method != "POST" {
			t.Errorf("错误的请求: %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			t.Errorf("Content-Type 应为 form: %q", ct)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("解析表单失败: %v", err)
		}
		if r.PostForm.Get("share_code") != "sw1" || r.PostForm.Get("receive_code") != "pw" ||
			r.PostForm.Get("file_id") != "3001" || r.PostForm.Get("cid") != "888" {
			t.Errorf("转存表单不对: %v", r.PostForm)
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Write([]byte(`{"state":false,"errno":"990009","error":"上一个任务未完成"}`))
			return
		}
		w.Write([]byte(`{"state":true,"error":"","errno":"","data":{"pid":"888"}}`))
	})
	err := p.ShareReceive(context.Background(), "UID=1",
		ShareLink{ShareCode: "sw1", ReceiveCode: "pw"}, "3001", "888")
	if err != nil {
		t.Fatalf("990009 重试后应成功: %v", err)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("应重试一次（共 2 次），实际 %d 次", calls)
	}
}

func TestDeleteFilesWarnRetryAndForm(t *testing.T) {
	var calls int32
	var sawIgnore atomic.Bool
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rb/delete" || r.Method != "POST" {
			t.Errorf("错误的请求: %s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		if r.PostForm.Get("pid") != "3001" || r.PostForm.Get("fid[0]") != "f1" || r.PostForm.Get("fid[1]") != "f2" {
			t.Errorf("删除表单不对: %v", r.PostForm)
		}
		if r.PostForm.Get("ignore_warn") == "1" {
			sawIgnore.Store(true)
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Write([]byte(`{"state":false,"errno":"800007","error":"删除警告"}`))
			return
		}
		w.Write([]byte(`{"state":true,"error":"","errno":""}`))
	})
	err := p.DeleteFiles(context.Background(), "UID=1", "3001", []string{"f1", "f2"})
	if err != nil {
		t.Fatalf("800007 补 ignore_warn 后应成功: %v", err)
	}
	if atomic.LoadInt32(&calls) != 2 || !sawIgnore.Load() {
		t.Fatalf("应带 ignore_warn=1 重试一次: calls=%d ignore=%v", calls, sawIgnore.Load())
	}
}

func TestMkdirAndEnsureDir(t *testing.T) {
	// 目录树：root(0) → 已有 A(11) → 缺 B；期望 EnsureDir("/A/B/C") 返回新建 C 的 cid。
	var created []string
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files/add" {
			_ = r.ParseForm()
			name := r.PostForm.Get("cname")
			created = append(created, r.PostForm.Get("pid")+"/"+name)
			cid := "90"
			if name == "C" {
				cid = "91"
			}
			w.Write([]byte(`{"state":true,"cid":"` + cid + `","cname":"` + name + `"}`))
			return
		}
		// /files 列表
		cid := r.URL.Query().Get("cid")
		switch cid {
		case "0":
			w.Write([]byte(`{"state":true,"data":[{"fid":"","cid":"11","n":"A","fc":0}]}`))
		case "11":
			w.Write([]byte(`{"state":true,"data":[]}`))
		default:
			w.Write([]byte(`{"state":true,"data":[]}`))
		}
	})
	got, err := p.EnsureDir(context.Background(), "UID=1", "/A/B/C")
	if err != nil {
		t.Fatalf("EnsureDir 失败: %v", err)
	}
	if got != "91" {
		t.Fatalf("cid 应为 91，得到 %q", got)
	}
	if len(created) != 2 || created[0] != "11/B" || created[1] != "90/C" {
		t.Fatalf("应在已有 A 下建 B、再建 C: %v", created)
	}
	if cid, err := p.EnsureDir(context.Background(), "UID=1", "/"); err != nil || cid != "0" {
		t.Fatalf("根目录应为 cid=0: cid=%q err=%v", cid, err)
	}
}

func asAPIErr(err error, target **ErrP115API) bool {
	for err != nil {
		if e, ok := err.(*ErrP115API); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// 实测（2026-12-30）：115 share/snap 根层文件项的 "cid" 是数字 0（不是字符串），
// 目录项 cid 是字符串；若按 string 解析会让整条被静默跳过。
func TestShareSnapNumericFields(t *testing.T) {
	p := newShareServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":true,"errno":0,"error":"","data":{"count":2,"list":[
			{"cid":"3595176278333851012","fc":0,"n":"sub","pid":"0","s":1024},
			{"cid":0,"fc":1,"fid":"3595176285548053914","n":"probe-a.bin","s":2048}
		]}}`))
	})
	entries, err := p.ShareSnap(context.Background(), "UID=1", ShareLink{ShareCode: "swli", ReceiveCode: "bdb7"}, "0", 0, 0)
	if err != nil {
		t.Fatalf("ShareSnap 失败: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("应解析出 2 项（文件项 cid 为数字 0 不能丢），得到 %d: %+v", len(entries), entries)
	}
	if !entries[0].IsDir || entries[0].ID != "3595176278333851012" || entries[0].Name != "sub" || entries[0].ParentCID != "0" {
		t.Fatalf("目录项解析不对: %+v", entries[0])
	}
	if entries[1].IsDir || entries[1].ID != "3595176285548053914" || entries[1].Name != "probe-a.bin" || entries[1].Size != 2048 || entries[1].ParentCID != "0" {
		t.Fatalf("文件项解析不对: %+v", entries[1])
	}
}
