// p115_mover_library_test.go 已整理目录（媒体库根）接线测试：
// LibraryCID/LibraryDir 配置后 targetDir 相对媒体库根解析；未配置时行为不变（从 115 根解析）。
package organize

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// libraryMover 构造带 fake 115 的 mover。
func libraryMover(t *testing.T, f *fake115Server, cfg P115MoverConfig) *P115Mover {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(srv.Close)
	cfg.Cookie = "UID=u; CID=c; SEID=s"
	cfg.BaseURL = srv.URL
	if cfg.MinReadGap <= 0 {
		cfg.MinReadGap = time.Millisecond
	}
	if cfg.MinWriteGap <= 0 {
		cfg.MinWriteGap = time.Millisecond
	}
	return NewP115Mover(cfg)
}

func TestP115MoverLibraryCID_RelativeToLibraryRoot(t *testing.T) {
	f := newFake115Server(t)
	lib := f.addDir("0", "媒体库")
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "让子弹飞.2010.mkv", 1024)

	m := libraryMover(t, f, P115MoverConfig{
		InboxDir:   "待整理",
		InboxCID:   pending.id,
		LibraryCID: lib.id,
	})
	skipped, err := m.Move(context.Background(), "待整理/让子弹飞.2010.mkv", "电影/华语/让子弹飞 (2010)/让子弹飞 (2010) - 1080p.mkv")
	if err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if skipped {
		t.Fatalf("skipped = true, want false")
	}
	// 「电影」目录应建在媒体库根下，而不是 115 根下
	movie := f.findDir(lib.id, "电影")
	if movie == nil {
		t.Fatal("电影 dir missing under library root")
	}
	if f.findDir("0", "电影") != nil {
		t.Error("电影 dir should NOT be created at 115 root")
	}
	if len(f.adds) != 3 {
		t.Fatalf("adds = %d (%v), want 3 (电影 + 华语 + 片名目录)", len(f.adds), f.adds)
	}
	if f.adds[0].Get("pid") != lib.id || f.adds[0].Get("cname") != "电影" {
		t.Errorf("first add = %v, want pid=%s cname=电影", f.adds[0], lib.id)
	}
	// move 表单的 pid 应是库根下的最终目录
	film := f.findDir(f.findDir(lib.id, "电影").id, "华语")
	filmYear := f.findDir(film.id, "让子弹飞 (2010)")
	if filmYear == nil {
		t.Fatal("让子弹飞 (2010) dir missing")
	}
	if len(f.moves) != 1 || f.moves[0].Get("pid") != filmYear.id {
		t.Fatalf("move form = %v, want pid=%s", f.moves, filmYear.id)
	}
}

func TestP115MoverLibraryCID_ZeroOrEmpty_FallsBackToRoot(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "让子弹飞.2010.mkv", 1024)
	f.addDir("0", "电影")

	for _, tc := range []struct {
		name       string
		libraryCID string
	}{
		{"empty", ""},
		{"zero", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f2 := newFake115Server(t)
			pending2 := f2.addDir("0", "待整理")
			f2.addFile(pending2.id, "让子弹飞.2010.mkv", 1024)
			f2.addDir("0", "电影")
			m := libraryMover(t, f2, P115MoverConfig{InboxDir: "待整理", InboxCID: pending2.id, LibraryCID: tc.libraryCID})
			if _, err := m.Move(context.Background(), "待整理/让子弹飞.2010.mkv", "电影/华语/让子弹飞.mkv"); err != nil {
				t.Fatalf("Move err: %v", err)
			}
			// 从 115 根解析：电影 已存在，只建 华语
			if len(f2.adds) != 1 || f2.adds[0].Get("cname") != "华语" {
				t.Fatalf("adds = %v, want only 华语 under root 电影", f2.adds)
			}
			if f2.findDir("0", "电影") == nil {
				t.Fatal("电影 should resolve from root")
			}
		})
	}
}

func TestP115MoverLibraryDir_ResolvedFromRoot(t *testing.T) {
	f := newFake115Server(t)
	lib := f.addDir("0", "媒体库")
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 1)

	m := libraryMover(t, f, P115MoverConfig{InboxDir: "待整理", InboxCID: pending.id, LibraryDir: "媒体库"})
	if _, err := m.Move(context.Background(), "待整理/a.mkv", "电影/a.mkv"); err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if f.findDir(lib.id, "电影") == nil {
		t.Fatal("电影 dir missing under library dir")
	}
}

func TestP115MoverLibraryDir_MissingRoot(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 1)

	m := libraryMover(t, f, P115MoverConfig{InboxDir: "待整理", InboxCID: pending.id, LibraryDir: "不存在的库根"})
	_, err := m.Move(context.Background(), "待整理/a.mkv", "电影/a.mkv")
	if err == nil || !strings.Contains(err.Error(), "媒体库根目录不存在") {
		t.Fatalf("err = %v, want 媒体库根目录不存在", err)
	}
}
