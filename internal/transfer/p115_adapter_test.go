package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pandanexus/internal/netdisk"
)

// fake115 是一个最小 115 webapi：files / share/snap / share/receive / files/add / rb/delete。
type fake115 struct {
	mu       sync.Mutex
	dirs     map[string]string           // 目录 cid → 名称
	parent   map[string]string           // 目录 cid → 父 cid
	files    map[string][]fake115Item    // 父 cid → 条项
	receives []map[string]string         // 收到的转存表单
	deletes  []map[string]string         // 收到的删除表单
	share    map[string][]fakeSharedItem // 分享内 cid → 条项
}

type fake115Item struct {
	ID    string
	Name  string
	IsDir bool
	Size  int64
}

type fakeSharedItem struct {
	fake115Item
	CID string
}

func newFake115(t *testing.T) (*fake115, *netdisk.P115) {
	t.Helper()
	f := &fake115{
		dirs:   map[string]string{},
		parent: map[string]string{},
		files:  map[string][]fake115Item{},
		share:  map[string][]fakeSharedItem{},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	cli := netdisk.NewP115()
	cli.WebBase = srv.URL
	cli.HTTP = srv.Client()
	return f, cli
}

func (f *fake115) addDir(parentCID, cid, name string) {
	f.dirs[cid] = name
	f.parent[cid] = parentCID
	f.files[parentCID] = append(f.files[parentCID], fake115Item{ID: cid, Name: name, IsDir: true})
}

func (f *fake115) addFile(parentCID, fid, name string, size int64) {
	f.files[parentCID] = append(f.files[parentCID], fake115Item{ID: fid, Name: name, Size: size})
}

func (f *fake115) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/files":
		cid := r.URL.Query().Get("cid")
		if cid == "" {
			cid = "0"
		}
		var out []map[string]any
		for _, it := range f.files[cid] {
			e := map[string]any{"fid": it.ID, "cid": cid, "n": it.Name, "s": it.Size, "fc": 1}
			if it.IsDir {
				e = map[string]any{"fid": "", "cid": it.ID, "n": it.Name, "fc": 0}
			}
			out = append(out, e)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": out})
	case "/share/snap":
		cid := r.URL.Query().Get("cid")
		var out []map[string]any
		for _, it := range f.share[cid] {
			e := map[string]any{"fid": it.ID, "cid": cid, "n": it.Name, "s": it.Size, "fc": 1}
			if it.IsDir {
				e = map[string]any{"fid": "", "cid": it.CID, "n": it.Name, "fc": 0}
			}
			out = append(out, e)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{"list": out}})
	case "/share/receive":
		_ = r.ParseForm()
		form := map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		f.receives = append(f.receives, form)
		_, _ = w.Write([]byte(`{"state":true,"error":"","errno":""}`))
	case "/rb/delete":
		_ = r.ParseForm()
		form := map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		f.deletes = append(f.deletes, form)
		// 真实效果：从父目录列表里移除
		pid := r.PostForm.Get("pid")
		var kept []fake115Item
		for _, it := range f.files[pid] {
			removed := false
			for i := 0; i < 10; i++ {
				if r.PostForm.Get(fmt.Sprintf("fid[%d]", i)) == it.ID {
					removed = true
				}
			}
			if !removed {
				kept = append(kept, it)
			}
		}
		f.files[pid] = kept
		_, _ = w.Write([]byte(`{"state":true,"error":"","errno":""}`))
	case "/files/add":
		_ = r.ParseForm()
		pid, name := r.PostForm.Get("pid"), r.PostForm.Get("cname")
		cid := fmt.Sprintf("new-%s-%s", pid, name)
		f.addDir(pid, cid, name)
		_, _ = w.Write([]byte(`{"state":true,"cid":"` + cid + `"}`))
	default:
		http.NotFound(w, r)
	}
}

func newAdapter(t *testing.T) (*fake115, *P115Adapter) {
	t.Helper()
	f, cli := newFake115(t)
	st := newTestStore(t)
	cred := newTestCred(t, st)
	return f, NewP115Adapter(cli, cred)
}

// ShareFiles 递归展开分享内的目录结构（Path 为相对路径）。
func TestP115AdapterShareFilesWalksDirs(t *testing.T) {
	f, a := newAdapter(t)
	f.share["0"] = []fakeSharedItem{
		{fake115Item: fake115Item{ID: "f1", Name: "readme.txt", Size: 12}},
		{fake115Item: fake115Item{Name: "季", IsDir: true}, CID: "d1"},
	}
	f.share["d1"] = []fakeSharedItem{
		{fake115Item: fake115Item{ID: "f2", Name: "ep1.mkv", Size: 100}},
		{fake115Item: fake115Item{Name: "子", IsDir: true}, CID: "d2"},
	}
	f.share["d2"] = []fakeSharedItem{
		{fake115Item: fake115Item{ID: "f3", Name: "ep2.mkv", Size: 200}},
	}
	files, err := a.ShareFiles(context.Background(), "https://115.com/s/swabc?password=pw")
	if err != nil {
		t.Fatalf("ShareFiles 失败: %v", err)
	}
	got := map[string]int64{}
	for _, x := range files {
		got[x.Path] = x.Size
	}
	want := map[string]int64{"readme.txt": 12, "季/ep1.mkv": 100, "季/子/ep2.mkv": 200}
	if len(got) != len(want) {
		t.Fatalf("文件清单不对: %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("缺/错 %s: 期望 %d，得到 %v（全部: %v）", k, v, got[k], got)
		}
	}
}

// SaveShare 对分享根层每一项逐个转存，目录项传其 cid、文件项传 fid，目标是目标目录 cid。
func TestP115AdapterSaveShareReceivesRootItems(t *testing.T) {
	f, a := newAdapter(t)
	f.addDir("0", "900", "待整理")
	f.share["0"] = []fakeSharedItem{
		{fake115Item: fake115Item{ID: "f1", Name: "readme.txt", Size: 12}},
		{fake115Item: fake115Item{Name: "季", IsDir: true}, CID: "d1"},
	}
	if err := a.SaveShare(context.Background(), "https://115.com/s/swabc?password=pw", "/待整理"); err != nil {
		t.Fatalf("SaveShare 失败: %v", err)
	}
	if len(f.receives) != 2 {
		t.Fatalf("应对根层 2 项各调一次转存，实际 %d 次: %v", len(f.receives), f.receives)
	}
	ids := []string{f.receives[0]["file_id"], f.receives[1]["file_id"]}
	if !(ids[0] == "f1" && ids[1] == "d1") && !(ids[0] == "d1" && ids[1] == "f1") {
		t.Fatalf("file_id 应为 fid 与目录 cid: %v", ids)
	}
	for _, form := range f.receives {
		if form["cid"] != "900" || form["share_code"] != "swabc" || form["receive_code"] != "pw" {
			t.Fatalf("转存表单不对: %v", form)
		}
	}
}

// Delete 找到父目录与条目 fid，调 rb/delete（带 pid）；不存在视为成功；拒绝删根。
func TestP115AdapterDelete(t *testing.T) {
	f, a := newAdapter(t)
	f.addDir("0", "900", "待整理")
	f.addFile("900", "5001", "a.mkv", 10)
	if err := a.Delete(context.Background(), "/待整理/a.mkv"); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if len(f.deletes) != 1 || f.deletes[0]["pid"] != "900" || f.deletes[0]["fid[0]"] != "5001" {
		t.Fatalf("删除请求不对: %v", f.deletes)
	}
	// 幂等：已不存在
	if err := a.Delete(context.Background(), "/待整理/a.mkv"); err != nil {
		t.Fatalf("删除不存在的文件应成功: %v", err)
	}
	// 父目录不存在同样幂等
	if err := a.Delete(context.Background(), "/不存在目录/x.mkv"); err != nil {
		t.Fatalf("父目录不存在应视为已删除: %v", err)
	}
	if err := a.Delete(context.Background(), "/"); err == nil {
		t.Fatal("拒绝删除根目录")
	}
}

// 错误分类：分享码错误（state=false + errno）应带业务码（供 ClassifyError 使用）。
func TestP115AdapterShareFilesErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":false,"error":"访问码错误","errno":"4100019"}`))
	}))
	defer srv.Close()
	cli := netdisk.NewP115()
	cli.WebBase = srv.URL
	cli.HTTP = srv.Client()
	st := newTestStore(t)
	a := NewP115Adapter(cli, newTestCred(t, st))
	_, err := a.ShareFiles(context.Background(), "https://115.com/s/swabc?password=bad")
	if err == nil {
		t.Fatal("应报错")
	}
	if f := ClassifyError(0, "", err); f.Kind == FailNotImplemented {
		t.Fatalf("不应归类为实现缺失: %+v", f)
	}
	if !strings.Contains(err.Error(), "4100019") {
		t.Fatalf("错误里应保留业务码: %v", err)
	}
}
