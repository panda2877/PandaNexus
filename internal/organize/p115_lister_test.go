package organize

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP115ListerListByCID(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	pending.id = "777"
	f.addFile("777", "b.mkv", 10)
	f.addFile("777", "a.mkv", 20)
	f.addFile("777", "notes.txt", 5)
	f.addDir("777", "子目录")

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		InboxCID:    "777",
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	l := NewP115Lister(m, "待整理", "777")
	entries, err := l.List(context.Background(), "待整理")
	if err != nil {
		t.Fatalf("List err: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want 2 media files", entries)
	}
	if entries[0].Name != "a.mkv" || entries[0].Path != "待整理/a.mkv" ||
		entries[1].Name != "b.mkv" || entries[1].Path != "待整理/b.mkv" {
		t.Fatalf("entries = %+v, want sorted a.mkv/b.mkv", entries)
	}
	if len(f.lists) != 1 {
		t.Fatalf("lists = %d (%v), want exactly 1 by cid", len(f.lists), f.lists)
	}
	if got := f.lists[0].Get("cid"); got != "777" {
		t.Fatalf("list cid = %q, want 777 (不应请求根目录)", got)
	}
}

func TestP115ListerListResolvesFromRootWhenNoCID(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 10)

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
	})
	l := NewP115Lister(m, "待整理", "0")
	entries, err := l.List(context.Background(), "待整理")
	if err != nil {
		t.Fatalf("List err: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "待整理/a.mkv" {
		t.Fatalf("entries = %+v", entries)
	}
	// 不存在目录 → 空列表、无错误
	entries, err = l.List(context.Background(), "不存在")
	if err != nil || len(entries) != 0 {
		t.Fatalf("missing dir: entries=%+v err=%v", entries, err)
	}
}

func TestP115MoverSourceInboxUsesInboxCIDShortcut(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	pending.id = "888"
	file := f.addFile("888", "a.mkv", 10)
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
	skipped, err := m.Move(context.Background(), "待整理/a.mkv", "电影/out.mkv")
	if err != nil {
		t.Fatalf("Move err: %v", err)
	}
	if skipped {
		t.Fatal("skipped = true, want false")
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d", len(f.moves))
	}
	if got := f.moves[0].Get("pid"); got != movie.id {
		t.Errorf("move pid = %q, want %q", got, movie.id)
	}
	if got := f.moves[0].Get("fid[0]"); got != file.id {
		t.Errorf("move fid[0] = %q, want %q", got, file.id)
	}
	rootLists := 0
	inboxLists := 0
	for _, q := range f.lists {
		switch q.Get("cid") {
		case "0":
			rootLists++
		case "888":
			inboxLists++
		}
	}
	// 目标 ensureDir/list 各一次根目录解析以外，源路径不再从根逐级 findDir「待整理」
	if rootLists != 1 {
		t.Errorf("root list count = %d, want 1 (源路径应走 InboxCID 快捷)", rootLists)
	}
	if inboxLists == 0 {
		t.Errorf("inbox cid 888 未被列出: %v", f.lists)
	}
}

func TestP115ThrottleOrderAndIntervals(t *testing.T) {
	f := newFake115Server(t)
	pending := f.addDir("0", "待整理")
	f.addFile(pending.id, "a.mkv", 10)
	f.addDir("0", "电影")

	var mu sync.Mutex
	now := time.Unix(1000, 0)
	var sleeps []time.Duration
	type reqRec struct {
		method string
		path   string
		cid    string
		at     time.Time
	}
	var reqs []reqRec
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, reqRec{method: r.Method, path: r.URL.Path, cid: r.URL.Query().Get("cid"), at: now})
		mu.Unlock()
		f.serveHTTP(w, r)
	}))
	defer srv.Close()

	start := time.Unix(1000, 0)
	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		MinReadGap:  100 * time.Millisecond,
		MinWriteGap: 300 * time.Millisecond,
		Jitter:      0.5,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			now = now.Add(d)
			mu.Unlock()
			return nil
		},
	})
	if _, err := m.Move(context.Background(), "待整理/a.mkv", "新目录/子目录/a.mkv"); err != nil {
		t.Fatalf("Move err: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) < 5 {
		t.Fatalf("reqs = %d, want >=5", len(reqs))
	}
	if !reqs[0].at.Equal(start) {
		t.Errorf("首个请求前不应等待: at=%v start=%v", reqs[0].at, start)
	}
	if reqs[0].method != http.MethodGet || reqs[0].path != "/files" {
		t.Errorf("首个请求应只读 listDir, got %s %s", reqs[0].method, reqs[0].path)
	}
	var readTimes, writeTimes []time.Time
	var readOrder, writeOrder []string
	for _, r := range reqs {
		if r.method == http.MethodGet {
			readTimes = append(readTimes, r.at)
			readOrder = append(readOrder, r.cid)
		} else {
			writeTimes = append(writeTimes, r.at)
			writeOrder = append(writeOrder, r.path)
		}
	}
	if len(readTimes) < 2 || len(writeTimes) < 2 {
		t.Fatalf("reads=%d writes=%d, want >=2 each", len(readTimes), len(writeTimes))
	}
	for i := 1; i < len(readTimes); i++ {
		gap := readTimes[i].Sub(readTimes[i-1])
		// 读间隔至少 100ms；中间夹写操作时读-读间隔会包含写等待，故不设上限。
		if gap < 100*time.Millisecond {
			t.Errorf("read gap[%d] = %v, want >=100ms (order=%v)", i, gap, readOrder)
		}
	}
	for i := 1; i < len(writeTimes); i++ {
		gap := writeTimes[i].Sub(writeTimes[i-1])
		if gap < 300*time.Millisecond || gap > 450*time.Millisecond {
			t.Errorf("write gap[%d] = %v, want [300ms,450ms] (order=%v)", i, gap, writeOrder)
		}
	}
	// 写请求只有 addDir / move
	if strings.Join(writeOrder, ",") != "/files/add,/files/add,/files/move" {
		t.Errorf("write order = %v", writeOrder)
	}
	if len(sleeps) == 0 {
		t.Error("应通过注入 Sleep 等待节流间隔")
	}
	// 前两次等待均为读请求：抖动后应在 [100ms,150ms] 内
	for i := 0; i < 2 && i < len(sleeps); i++ {
		if sleeps[i] < 100*time.Millisecond || sleeps[i] > 150*time.Millisecond {
			t.Errorf("read sleep[%d] = %v, want [100ms,150ms]", i, sleeps[i])
		}
	}
	// 写等待抖动上限 450ms
	for i, d := range sleeps {
		if d > 450*time.Millisecond {
			t.Errorf("sleep[%d] = %v, 超过写间隔抖动上限 450ms", i, d)
		}
	}
}

func TestP115RateLimit429AndStateFalseCallOnRateLimit(t *testing.T) {
	t.Run("list HTTP 429", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"state":false,"error":"too many requests"}`))
		}))
		defer srv.Close()
		var got []error
		m := NewP115Mover(P115MoverConfig{
			Cookie:      "UID=u; CID=c; SEID=s",
			BaseURL:     srv.URL,
			InboxDir:    "待整理",
			InboxCID:    "321",
			MinReadGap:  time.Millisecond,
			MinWriteGap: time.Millisecond,
			OnRateLimit: func(_ context.Context, err error) { got = append(got, err) },
		})
		l := NewP115Lister(m, "待整理", "321")
		_, err := l.List(context.Background(), "待整理")
		if !errors.Is(err, ErrP115RateLimited) {
			t.Fatalf("err = %v, want ErrP115RateLimited", err)
		}
		var rl *P115RateLimitError
		if !errors.As(err, &rl) || rl.Status != http.StatusTooManyRequests || rl.Op != "列目录" {
			t.Fatalf("rate limit err = %#v", err)
		}
		if len(got) != 1 || !errors.Is(got[0], ErrP115RateLimited) {
			t.Fatalf("OnRateLimit calls = %v, want 1", got)
		}
		if calls != 1 {
			t.Fatalf("HTTP calls = %d, want 1 (不自动重试)", calls)
		}
	})

	t.Run("list state false errno 590075", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":false,"error":"频繁操作","errno":590075}`))
		}))
		defer srv.Close()
		var got []error
		m := NewP115Mover(P115MoverConfig{
			Cookie:      "UID=u; CID=c; SEID=s",
			BaseURL:     srv.URL,
			InboxDir:    "待整理",
			InboxCID:    "321",
			MinReadGap:  time.Millisecond,
			MinWriteGap: time.Millisecond,
			OnRateLimit: func(_ context.Context, err error) { got = append(got, err) },
		})
		l := NewP115Lister(m, "待整理", "321")
		_, err := l.List(context.Background(), "待整理")
		if !errors.Is(err, ErrP115RateLimited) {
			t.Fatalf("err = %v, want ErrP115RateLimited", err)
		}
		if len(got) != 1 {
			t.Fatalf("OnRateLimit calls = %d, want 1", len(got))
		}
		if calls != 1 {
			t.Fatalf("HTTP calls = %d, want 1", calls)
		}
	})

	t.Run("move state false errno 590075", func(t *testing.T) {
		var moveCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/files/move" {
				moveCalls++
				_, _ = w.Write([]byte(`{"state":false,"error":"操作频繁，请稍后再试","errno":590075}`))
				return
			}
			if r.URL.Path == "/files" {
				cid := r.URL.Query().Get("cid")
				if cid == "321" {
					_, _ = w.Write([]byte(`{"state":true,"data":[{"fid":"11","cid":"321","pid":"321","n":"a.mkv","s":10}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"state":true,"data":[]}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()
		var got []error
		m := NewP115Mover(P115MoverConfig{
			Cookie:      "UID=u; CID=c; SEID=s",
			BaseURL:     srv.URL,
			InboxDir:    "待整理",
			InboxCID:    "321",
			MinReadGap:  time.Millisecond,
			MinWriteGap: time.Millisecond,
			OnRateLimit: func(_ context.Context, err error) { got = append(got, err) },
		})
		_, err := m.Move(context.Background(), "待整理/a.mkv", "out.mkv")
		if !errors.Is(err, ErrP115RateLimited) {
			t.Fatalf("err = %v, want ErrP115RateLimited", err)
		}
		var rl *P115RateLimitError
		if !errors.As(err, &rl) || rl.Op != "移动" || rl.Status != 0 {
			t.Fatalf("rate limit err = %#v", err)
		}
		if len(got) != 1 {
			t.Fatalf("OnRateLimit calls = %d, want 1", len(got))
		}
		if moveCalls != 1 {
			t.Fatalf("move calls = %d, want 1 (不自动重试)", moveCalls)
		}
	})
}

func TestP115BlockedSkipsAllRequests(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"state":true,"data":[]}`))
	}))
	defer srv.Close()

	m := NewP115Mover(P115MoverConfig{
		Cookie:      "UID=u; CID=c; SEID=s",
		BaseURL:     srv.URL,
		InboxDir:    "待整理",
		InboxCID:    "321",
		MinReadGap:  time.Millisecond,
		MinWriteGap: time.Millisecond,
		Blocked:     func(context.Context) bool { return true },
		Sleep: func(context.Context, time.Duration) error {
			t.Fatal("冷却中不应进入节流等待")
			return nil
		},
	})
	l := NewP115Lister(m, "待整理", "321")
	if _, err := l.List(context.Background(), "待整理"); !errors.Is(err, ErrP115Cooling) {
		t.Fatalf("List err = %v, want ErrP115Cooling", err)
	}
	if _, err := m.Move(context.Background(), "待整理/a.mkv", "电影/a.mkv"); !errors.Is(err, ErrP115Cooling) {
		t.Fatalf("Move err = %v, want ErrP115Cooling", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0 (冷却中完全不发请求)", calls)
	}
}

// 确保测试里可解析表单（供将来扩展断言使用）。
var _ = url.Values{}
