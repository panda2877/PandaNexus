package organize

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fake115Node struct {
	id       string
	name     string
	parent   string
	isDir    bool
	size     string
	children []*fake115Node
}

type fake115Server struct {
	t        *testing.T
	nextID   int
	root     *fake115Node
	mu       sync.Mutex
	moves    []url.Values
	adds     []url.Values
	lists    []url.Values
	failMove bool
}

func newFake115Server(t *testing.T) *fake115Server {
	t.Helper()
	f := &fake115Server{t: t, nextID: 1000, root: &fake115Node{id: "0", name: "root", isDir: true}}
	return f
}

func (f *fake115Server) findDir(parentID, name string) *fake115Node {
	var search func(n *fake115Node) *fake115Node
	search = func(n *fake115Node) *fake115Node {
		if n.id == parentID {
			for _, c := range n.children {
				if c.isDir && c.name == name {
					return c
				}
			}
			return nil
		}
		for _, c := range n.children {
			if r := search(c); r != nil {
				return r
			}
		}
		return nil
	}
	return search(f.root)
}

func (f *fake115Server) findNode(id string) *fake115Node {
	var walk func(n *fake115Node) *fake115Node
	walk = func(n *fake115Node) *fake115Node {
		if n.id == id {
			return n
		}
		for _, c := range n.children {
			if r := walk(c); r != nil {
				return r
			}
		}
		return nil
	}
	return walk(f.root)
}

func (f *fake115Server) addDir(parentID, name string) *fake115Node {
	parent := f.findNode(parentID)
	if parent == nil {
		f.t.Errorf("addDir parent %s not found", parentID)
		return nil
	}
	f.nextID++
	n := &fake115Node{id: itoa(f.nextID), name: name, parent: parentID, isDir: true}
	parent.children = append(parent.children, n)
	return n
}

func (f *fake115Server) addFile(parentID, name string, size int) *fake115Node {
	parent := f.findNode(parentID)
	if parent == nil {
		f.t.Errorf("addFile parent %s not found", parentID)
		return nil
	}
	f.nextID++
	n := &fake115Node{id: itoa(f.nextID), name: name, parent: parentID, isDir: false, size: itoa(size)}
	parent.children = append(parent.children, n)
	return n
}

func itoa(n int) string { return strconv.Itoa(n) }

func (f *fake115Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := r.Header.Get("Cookie"); got != "UID=u; CID=c; SEID=s" {
		f.t.Errorf("cookie header = %q", got)
	}
	if got := r.Header.Get("Referer"); got != "https://115.com/" {
		f.t.Errorf("referer = %q", got)
	}
	if !strings.Contains(r.Header.Get("User-Agent"), "Chrome") {
		f.t.Errorf("user-agent = %q", r.Header.Get("User-Agent"))
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/files":
		f.lists = append(f.lists, r.URL.Query())
		cid := r.URL.Query().Get("cid")
		n := f.findNode(cid)
		if n == nil {
			writeJSON(w, map[string]any{"state": false, "error": "目录不存在", "errno": 50006})
			return
		}
		data := make([]map[string]any, 0, len(n.children))
		for _, c := range n.children {
			if c.isDir {
				data = append(data, map[string]any{"cid": c.id, "pid": n.id, "n": c.name, "fid": "0", "s": 0})
			} else {
				data = append(data, map[string]any{"fid": c.id, "cid": n.id, "pid": n.id, "n": c.name, "s": c.size})
			}
		}
		writeJSON(w, map[string]any{"state": true, "data": data, "count": len(data)})
	case r.Method == http.MethodPost && r.URL.Path == "/files/add":
		_ = r.ParseForm()
		f.adds = append(f.adds, r.PostForm)
		pid := r.PostForm.Get("pid")
		cname := r.PostForm.Get("cname")
		if pid == "" || cname == "" {
			writeJSON(w, map[string]any{"state": false, "error": "参数错误", "errno": 50001})
			return
		}
		// 已存在同名目录视为幂等成功
		if f.findDir(pid, cname) == nil {
			f.addDir(pid, cname)
		}
		writeJSON(w, map[string]any{"state": true, "cid": "", "cname": cname})
	case r.Method == http.MethodPost && r.URL.Path == "/files/move":
		_ = r.ParseForm()
		f.moves = append(f.moves, r.PostForm)
		if f.failMove {
			writeJSON(w, map[string]any{"state": false, "error": "文件不存在或已删除", "errno": 50015})
			return
		}
		pid := r.PostForm.Get("pid")
		target := f.findNode(pid)
		if target == nil {
			writeJSON(w, map[string]any{"state": false, "error": "目标目录不存在", "errno": 50006})
			return
		}
		var ids []string
		for i := 0; ; i++ {
			v := r.PostForm.Get("fid[" + itoa(i) + "]")
			if v == "" {
				break
			}
			ids = append(ids, v)
		}
		for i := 0; ; i++ {
			v := r.PostForm.Get("cid[" + itoa(i) + "]")
			if v == "" {
				break
			}
			ids = append(ids, v)
		}
		for _, id := range ids {
			node := f.findNode(id)
			if node == nil {
				writeJSON(w, map[string]any{"state": false, "error": "源不存在", "errno": 50015})
				return
			}
			oldParent := f.findNode(node.parent)
			if oldParent != nil {
				for i, c := range oldParent.children {
					if c == node {
						oldParent.children = append(oldParent.children[:i], oldParent.children[i+1:]...)
						break
					}
				}
			}
			node.parent = pid
			target.children = append(target.children, node)
		}
		writeJSON(w, map[string]any{"state": true, "errno": 0})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func TestP115MoverMoveFileWithSidecarsAndMkdir(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "星际穿越.2014.1080p.mkv", 1024)
	f.addFile(pending.id, "星际穿越.2014.1080p.nfo", 12)
	f.addFile(pending.id, "星际穿越.2014.1080p.zh.srt", 34)
	f.addFile(pending.id, "unrelated.srt", 56)
	f.addDir("0", "电影")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	skipped, err := m.Move(context.Background(),
		"待整理/星际穿越.2014.1080p.mkv",
		"电影/欧美/星际穿越 (2014)/星际穿越 (2014) - 1080p.mkv")
	if err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if skipped {
		t.Fatalf("skipped = true, want false")
	}

	// 逐级建目录：欧美、星际穿越 (2014)
	if len(f.adds) != 2 {
		t.Fatalf("adds = %d (%v), want 2", len(f.adds), f.adds)
	}
	movieDir := f.findDir("0", "电影")
	if movieDir == nil {
		t.Fatal("电影 dir missing")
	}
	if f.adds[0].Get("cname") != "欧美" || f.adds[0].Get("pid") != movieDir.id {
		t.Errorf("first add form = %v, want pid=%s", f.adds[0], movieDir.id)
	}
	oumeiDir := f.findDir(movieDir.id, "欧美")
	if oumeiDir == nil {
		t.Fatal("欧美 dir not created")
	}
	if f.adds[1].Get("cname") != "星际穿越 (2014)" || f.adds[1].Get("pid") != oumeiDir.id {
		t.Errorf("second add form = %v, want pid=%s", f.adds[1], oumeiDir.id)
	}

	if len(f.moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(f.moves))
	}
	mv := f.moves[0]
	// parent cid 应为建出来的二级目录
	wantDir := f.findDir("0", "电影")
	if wantDir == nil {
		t.Fatal("电影 dir missing")
	}
	oumei := f.findDir(wantDir.id, "欧美")
	if oumei == nil {
		t.Fatal("欧美 dir not created")
	}
	leaf := f.findDir(oumei.id, "星际穿越 (2014)")
	if leaf == nil {
		t.Fatal("leaf dir not created")
	}
	if mv.Get("pid") != leaf.id {
		t.Errorf("move pid = %q, want %q", mv.Get("pid"), leaf.id)
	}
	if mv.Get("fid[0]") == "" {
		t.Errorf("missing fid[0]: %v", mv)
	}
	if mv.Get("fid[1]") == "" || mv.Get("fid[2]") == "" {
		t.Errorf("sidecars not included: %v", mv)
	}
	if mv.Get("fid[3]") != "" {
		t.Errorf("unexpected extra fid: %v", mv)
	}
	if mv.Get("cid[0]") != "" {
		t.Errorf("file move should not set cid[0]: %v", mv)
	}
	// 移动后主文件 + 2 个附属文件共 3 个在目标目录
	if len(leaf.children) != 3 {
		t.Errorf("leaf children = %d, want 3", len(leaf.children))
	}
	// 不相关文件留在原目录
	if len(pending.children) != 1 || pending.children[0].name != "unrelated.srt" {
		t.Errorf("pending children = %+v", pending.children)
	}
}

func TestP115MoverSkippedWhenTargetExists(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 10)
	movie := f.addDir("0", "电影")
	leaf := f.addDir(movie.id, "A (2020)")
	f.addFile(leaf.id, "A (2020) - 1080p.mkv", 10)

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()
	m := NewP115Mover(P115MoverConfig{Cookie: "UID=u; CID=c; SEID=s", BaseURL: srv.URL, MinReadGap: time.Millisecond, MinWriteGap: time.Millisecond})

	skipped, err := m.Move(context.Background(), "待整理/a.mkv", "电影/A (2020)/A (2020) - 1080p.mkv")
	if err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if !skipped {
		t.Fatalf("skipped = false, want true")
	}
	if len(f.moves) != 0 {
		t.Errorf("move should not be called, got %v", f.moves)
	}

	// 源不存在但目标已存在 → skipped
	skipped, err = m.Move(context.Background(), "待整理/不存在.mkv", "电影/A (2020)/A (2020) - 1080p.mkv")
	if err != nil || !skipped {
		t.Fatalf("missing src + existing dst: skipped=%v err=%v", skipped, err)
	}
	// 源不存在且目标不存在 → error
	if _, err := m.Move(context.Background(), "待整理/不存在.mkv", "电影/A (2020)/没有.mkv"); err == nil {
		t.Fatalf("want error for missing src")
	}
}

func TestP115MoverDirectoryAndDynamicCookie(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	show := f.addDir(pending.id, "某剧")
	f.addFile(show.id, "S01E01.mkv", 10)
	f.addDir("0", "剧集")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	cookieCalls := 0
	m := NewP115Mover(P115MoverConfig{
		Cookie: "WRONG", // Cookies 应优先
		Cookies: func(ctx context.Context) (string, error) {
			cookieCalls++
			return "UID=u; CID=c; SEID=s", nil
		},
		BaseURL:     srv.URL,
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	skipped, err := m.Move(context.Background(), "待整理/某剧", "剧集/某剧")
	if err != nil || skipped {
		t.Fatalf("Move skipped=%v err=%v", skipped, err)
	}
	if cookieCalls == 0 {
		t.Errorf("Cookies func not called")
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d", len(f.moves))
	}
	mv := f.moves[0]
	if mv.Get("cid[0]") != show.id {
		t.Errorf("cid[0] = %q, want %q", mv.Get("cid[0]"), show.id)
	}
	if mv.Get("fid[0]") != "" {
		t.Errorf("dir move should not set fid[0]: %v", mv)
	}
}

func TestP115MoverStateFalseError(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 10)
	f.addDir("0", "电影")
	f.failMove = true

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()
	m := NewP115Mover(P115MoverConfig{Cookie: "UID=u; CID=c; SEID=s", BaseURL: srv.URL, MinReadGap: time.Millisecond, MinWriteGap: time.Millisecond})

	_, err := m.Move(context.Background(), "待整理/a.mkv", "电影/a.mkv")
	if err == nil {
		t.Fatal("want error when state=false")
	}
	if !strings.Contains(err.Error(), "50015") || !strings.Contains(err.Error(), "文件不存在") {
		t.Errorf("err = %v, want errno/error included", err)
	}
}

func TestP115MoverMissingCookie(t *testing.T) {
	m := NewP115Mover(P115MoverConfig{BaseURL: "http://127.0.0.1:1"})
	if _, err := m.Move(context.Background(), "a/b.mkv", "c/d.mkv"); err == nil || !strings.Contains(err.Error(), "cookie") {
		t.Fatalf("err = %v, want cookie error", err)
	}
}

// TestP115MoverNestedSourceResolvesFromInboxCID：嵌套源路径 待整理/S02/封神/xx.mkv 从 inboxCID 起步逐段下钻，
// 不从 115 根做 findDir。
func TestP115MoverNestedSourceResolvesFromInboxCID(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	pending.id = "888"
	s02 := f.addDir("888", "S02")
	fs := f.addDir(s02.id, "封神")
	file := f.addFile(fs.id, "xx.mkv", 100)
	movie := f.addDir("0", "电影")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		InboxCID:    "888",
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	skipped, err := m.Move(context.Background(), "待整理/S02/封神/xx.mkv", "电影/out.mkv")
	if err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if skipped {
		t.Fatal("skipped = true, want false")
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(f.moves))
	}
	if got := f.moves[0].Get("pid"); got != movie.id {
		t.Errorf("move pid = %q, want %q", got, movie.id)
	}
	if got := f.moves[0].Get("fid[0]"); got != file.id {
		t.Errorf("move fid[0] = %q, want %q", got, file.id)
	}
	rootLists := 0
	var cids []string
	for _, q := range f.lists {
		cids = append(cids, q.Get("cid"))
		if q.Get("cid") == "0" {
			rootLists++
		}
	}
	// 根目录仅用于目标路径 ensureDir（电影），源路径不得从根逐级 findDir「待整理」
	if rootLists != 1 {
		t.Errorf("root list count = %d (%v), want 1（源路径应走 inboxCID 下钻）", rootLists, cids)
	}
	joined := strings.Join(cids, ",")
	for _, want := range []string{"888", s02.id, fs.id} {
		if !strings.Contains(joined, want) {
			t.Errorf("requests cids = %v, want include %s", cids, want)
		}
	}
}

func TestP115MoverNestedSourceMissingSegment(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	pending.id = "888"
	s02 := f.addDir("888", "S02")
	f.addFile(s02.id, "a.mkv", 10)
	f.addDir("0", "电影")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		InboxCID:    "888",
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	_, err := m.Move(context.Background(), "待整理/S02/不存在/xx.mkv", "电影/out.mkv")
	if err == nil || !strings.Contains(err.Error(), "源路径不存在") {
		t.Fatalf("err = %v, want 源路径不存在", err)
	}
	if len(f.moves) != 0 {
		t.Fatalf("moves = %d, want 0", len(f.moves))
	}
	rootLists := 0
	for _, q := range f.lists {
		if q.Get("cid") == "0" {
			rootLists++
		}
	}
	if rootLists != 1 {
		t.Errorf("root list count = %d, want 1（源路径解析不应回退根遍历）", rootLists)
	}
}

func TestP115MoverNestedSourceFallsBackToFindDirWhenInboxCIDEmpty(t *testing.T) {
	for _, inboxCID := range []string{"", "0"} {
		t.Run("InboxCID="+inboxCID, func(t *testing.T) {
			f := newFake115Server(t)
			pending := f.addDir("0", "待整理")
			s02 := f.addDir(pending.id, "S02")
			file := f.addFile(s02.id, "xx.mkv", 10)
			movie := f.addDir("0", "电影")

			srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
			defer srv.Close()

			m := NewP115Mover(P115MoverConfig{
				Cookie:      "UID=u; CID=c; SEID=s",
				BaseURL:     srv.URL,
				InboxDir:    "待整理",
				InboxCID:    inboxCID,
				MinReadGap:  time.Millisecond,
				MinWriteGap: time.Millisecond,
			})
			skipped, err := m.Move(context.Background(), "待整理/S02/xx.mkv", "电影/out.mkv")
			if err != nil {
				t.Fatalf("Move err: %v", err)
			}
			if skipped {
				t.Fatal("skipped = true, want false")
			}
			if len(f.moves) != 1 || f.moves[0].Get("pid") != movie.id || f.moves[0].Get("fid[0]") != file.id {
				t.Fatalf("moves = %v, want pid=%s fid=%s", f.moves, movie.id, file.id)
			}
			// findDir 从根解析「待整理/S02」：根会被列多次（目录解析 + findDir 逐级）
			rootLists := 0
			for _, q := range f.lists {
				if q.Get("cid") == "0" {
					rootLists++
				}
			}
			if rootLists < 2 {
				t.Errorf("root list count = %d, want >=2（应回退 findDir）", rootLists)
			}
		})
	}
}

// 源目录名仅前缀相同（待整理2）不应命中 inboxCID 快捷路径。
func TestP115MoverInboxDirPrefixBoundary(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	pending.id = "888"
	other := f.addDir("0", "待整理2")
	file := f.addFile(other.id, "xx.mkv", 10)
	f.addDir("0", "电影")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		InboxCID:    "888",
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	skipped, err := m.Move(context.Background(), "待整理2/xx.mkv", "电影/out.mkv")
	if err != nil || skipped {
		t.Fatalf("Move skipped=%v err=%v", skipped, err)
	}
	if len(f.moves) != 1 || f.moves[0].Get("fid[0]") != file.id {
		t.Fatalf("moves = %v, want fid=%s", f.moves, file.id)
	}
}
