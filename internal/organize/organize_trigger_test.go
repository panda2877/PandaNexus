package organize

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"pandanexus/internal/store"
	"time"
)

type triggerSearcher struct {
	mu    sync.Mutex
	calls []string
}

func (s *triggerSearcher) Search(_ context.Context, query string, _ int, _ string) ([]Candidate, error) {
	s.mu.Lock()
	s.calls = append(s.calls, query)
	s.mu.Unlock()
	return []Candidate{{TMDBID: 157336, Kind: KindMovie, Title: "星际穿越", Year: 2014}}, nil
}

func (s *triggerSearcher) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

type gatedLister struct {
	local     LocalLister
	mu        sync.Mutex
	calls     int
	firstDone chan struct{}
}

func (g *gatedLister) List(ctx context.Context, dir string) ([]InboxEntry, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	if n == 1 {
		return []InboxEntry{}, nil
	}
	return g.local.List(ctx, dir)
}

func TestTriggerScanWakesScanLoop(t *testing.T) {
	st, root := newEnv(t)
	searcher := &triggerSearcher{}
	svc := NewService(st, searcher, nil, Config{Root: root, InboxDir: "待整理"})

	firstListed := make(chan struct{})
	lister := &gatedLister{
		local:     LocalLister{Root: root},
		firstDone: firstListed,
	}
	svc.SetLister(lister)

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		svc.ScanLoop(ctx, time.Hour)
	}()
	defer func() {
		cancel()
		<-loopDone
	}()

	// 等首轮扫描完成（首轮尚无可整理文件，但会触发一次 lister.List）
	deadline := time.After(2 * time.Second)
	for {
		lister.mu.Lock()
		n := lister.calls
		lister.mu.Unlock()
		if n >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("ScanLoop 首轮未在超时内调用 lister")
		case <-time.After(5 * time.Millisecond):
		}
	}

	writeFakeFile(t, root, "星际穿越.2014.1080p.mkv")
	svc.TriggerScan()

	deadline = time.After(2 * time.Second)
	for searcher.callCount() == 0 {
		select {
		case <-deadline:
			t.Fatal("TriggerScan 未在超时内唤醒 ScanLoop 扫描到文件")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestScanBlockedReturnsErrOrganizeBlocked(t *testing.T) {
	st, root := newEnv(t)
	writeFakeFile(t, root, "星际穿越.2014.1080p.mkv")
	searcher := &triggerSearcher{}
	lister := &gatedLister{local: LocalLister{Root: root}}
	blockedCalls := 0
	svc := NewService(st, searcher, nil, Config{
		Root:     root,
		InboxDir: "待整理",
		Blocked: func(context.Context) bool {
			blockedCalls++
			return true
		},
	})
	svc.SetLister(lister)

	results, err := svc.Scan(context.Background())
	if !errors.Is(err, ErrOrganizeBlocked) {
		t.Fatalf("Scan err = %v, want ErrOrganizeBlocked", err)
	}
	if len(results) != 0 {
		t.Fatalf("results = %+v, want empty", results)
	}
	if blockedCalls == 0 {
		t.Error("Blocked 未被检查")
	}
	lister.mu.Lock()
	calls := lister.calls
	lister.mu.Unlock()
	if calls != 0 {
		t.Errorf("lister calls = %d, want 0 (Blocked 时不得列目录)", calls)
	}
	if searcher.callCount() != 0 {
		t.Errorf("searcher calls = %d, want 0", searcher.callCount())
	}
	// 确保测试文件存在的路径符合预期（避免变量未使用并固定夹具形态）
	if _, err := os.Stat(filepath.Join(root, "待整理", "星际穿越.2014.1080p.mkv")); err != nil {
		t.Fatalf("fixture file stat: %v", err)
	}
}

// recordingMover 记录 Move 收到的路径，便于断言前缀剥离。
type recordingMover struct{ src, dst string }

func (m *recordingMover) Move(_ context.Context, src, dst string) (bool, error) {
	m.src, m.dst = src, dst
	return false, nil
}

// MoverAbsPathPrefix：115 场景传给 mover 的源/目标必须剥离本地盘前缀（云盘相对路径）。
func TestSrcMovePathStripsAbsPrefix(t *testing.T) {
	svc := NewService(nil, nil, &recordingMover{}, Config{
		Root:               "/opt/pandanexus/media",
		MoverAbsPathPrefix: "/opt/pandanexus/media",
	})
	got := svc.srcMovePath("/opt/pandanexus/media/待整理/S02/天残岭/天残岭（四）.mp4")
	if got != "待整理/S02/天残岭/天残岭（四）.mp4" {
		t.Fatalf("剥离前缀失败: got %q", got)
	}
	// 未配前缀（本地桩）→ 原样
	svc2 := NewService(nil, nil, &recordingMover{}, Config{Root: "/data/media"})
	if p := svc2.srcMovePath("/data/media/待整理/a.mkv"); p != "/data/media/待整理/a.mkv" {
		t.Fatalf("无前缀场景不应改动路径: got %q", p)
	}
	// 前缀不完整匹配（其他盘）→ 原样
	if p := svc.srcMovePath("/data/media/待整理/a.mkv"); p != "/data/media/待整理/a.mkv" {
		t.Fatalf("非前缀路径不应改动: got %q", p)
	}
}

// 端到端：unmatched 流程里传给 mover 的源/目标应已剥离前缀。
func TestOrganizeUnmatchedMoveUsesRelPathWithPrefix(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	rm := &recordingMover{}
	svc := NewService(st, &fakeSearcher{}, rm, Config{Root: root, MoverAbsPathPrefix: root})
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: "待整理/完全无法解析.mkv"})
	res, err := svc.Organize(ctx, itemID, "待整理/完全无法解析.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateUnmatched {
		t.Fatalf("state=%s reason=%s", res.State, res.Reason)
	}
	if rm.src != "待整理/完全无法解析.mkv" {
		t.Fatalf("mover 源路径未剥离前缀: %q", rm.src)
	}
	if rm.dst != "未识别/完全无法解析.mkv" {
		t.Fatalf("mover 目标路径未剥离前缀: %q", rm.dst)
	}
}
