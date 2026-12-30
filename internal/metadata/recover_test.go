package metadata

import (
	"context"
	"testing"
)

// flakyNetScraper 第一次按出网不可达失败，自愈后成功。
type flakyNetScraper struct {
	calls int
}

func (f *flakyNetScraper) Fetch(_ context.Context, q Query) (Card, error) {
	f.calls++
	if f.calls == 1 {
		return Card{}, ErrNetwork
	}
	return Card{TMDBID: q.TMDBID, Kind: "movie", Title: "恢复后成功", Year: 2024}, nil
}

// TestScrapeRecoversBeforeSuspending 出网不可达时先自愈再重试：自愈成功就不该挂起队列。
func TestScrapeRecoversBeforeSuspending(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	sc := &flakyNetScraper{}
	svc := NewService(st, sc, Config{Root: root})

	recovered := 0
	svc.SetRecover(func(context.Context) bool {
		recovered++
		return true
	})

	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 1, Kind: "movie", DirRel: "电影/恢复测试"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone {
		t.Fatalf("自愈后应成功，state=%s reason=%s", res.State, res.Reason)
	}
	if recovered != 1 {
		t.Errorf("应调用一次自愈钩子，实际 %d 次", recovered)
	}
	if svc.Suspended() {
		t.Error("自愈成功后不应挂起队列")
	}
}

// TestScrapeSuspendsWhenRecoveryFails 自愈失败才挂起队列。
func TestScrapeSuspendsWhenRecoveryFails(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	sc := &flakyNetScraper{}
	svc := NewService(st, sc, Config{Root: root})
	svc.SetRecover(func(context.Context) bool { return false })

	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 1, Kind: "movie", DirRel: "电影/挂起测试"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateSuspendedNetwork {
		t.Fatalf("自愈失败应挂起，state=%s", res.State)
	}
	if !svc.Suspended() {
		t.Error("队列应处于挂起状态")
	}
}
