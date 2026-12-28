package organize

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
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
