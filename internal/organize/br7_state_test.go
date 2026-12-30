package organize

import (
	"context"
	"testing"
	"time"

	"pandanexus/internal/health"
)

// BR-7.5：待整理条目首见时间落 SQLite，重启后延续（不重计），超阈值即告警；条目消失即清理。
func TestInboxFirstSeenPersistAcrossRestart(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	mgr := health.NewManager(st, nil)
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p := "待整理/某片.2020.1080p.mkv"
	lister := &staticLister{entries: []InboxEntry{{Path: p, Name: "某片.2020.1080p.mkv"}}}
	newSvc := func(now time.Time) *Service {
		svc := NewService(st, &fakeSearcher{}, nil, Config{
			Root: root, InboxDir: "待整理", Rules: DefaultRules(),
			StuckThreshold: time.Hour,
			Alerter:        mgr,
			Now:            func() time.Time { return now },
		})
		svc.SetLister(lister)
		return svc
	}

	svc1 := newSvc(t0)
	if _, err := svc1.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	persisted, err := st.ListInboxFirstSeen(ctx)
	if err != nil {
		t.Fatalf("ListInboxFirstSeen: %v", err)
	}
	if got, ok := persisted[p]; !ok || !got.Equal(t0) {
		t.Fatalf("首见时间应落库为 %s，got %+v", t0, persisted)
	}
	if _, ok := getAlert(t, st, health.AlertKeyOrganizeStuck); ok {
		t.Fatalf("首次扫描不应告警")
	}

	// 模拟进程重启：新 Service 从 SQLite 读回首见时间 t0，此刻已过 61 分钟 → 应告警。
	t1 := t0.Add(61 * time.Minute)
	svc2 := newSvc(t1)
	if got, ok := svc2.inboxFirstSeen[p]; !ok || !got.Equal(t0) {
		t.Fatalf("重启后应加载首见时间 %s，got %s (ok=%v)", t0, got, ok)
	}
	if _, err := svc2.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	a, ok := getAlert(t, st, health.AlertKeyOrganizeStuck)
	if !ok || a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("重启后按原首见时间续算应 open/warning: %+v", a)
	}
	// 重启后再次扫描不得把首见时间重写为 t1。
	if again, _ := st.ListInboxFirstSeen(ctx); !again[p].Equal(t0) {
		t.Fatalf("重启后再扫不应重计首见时间: got %s want %s", again[p], t0)
	}

	// 条目消失 → 内存与持久化行均清理 + Resolve。
	lister.entries = nil
	t2 := t1.Add(time.Minute)
	svc3 := newSvc(t2)
	if _, err := svc3.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListInboxFirstSeen(ctx); len(left) != 0 {
		t.Fatalf("条目消失后应清理持久化首见时间，got %+v", left)
	}
	if a, ok := getAlert(t, st, health.AlertKeyOrganizeStuck); !ok || a.State != "resolved" {
		t.Fatalf("清空后应 resolved: %+v", a)
	}
}

// BR-7.5：整理完成（gone）的条目清理持久化首见时间行。
func TestInboxFirstSeenGoneCleanupPersisted(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	p := "待整理/某片.2020.1080p.mkv"
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := st.SetInboxFirstSeen(ctx, p, t0); err != nil {
		t.Fatalf("SetInboxFirstSeen: %v", err)
	}
	svc := NewService(st, &fakeSearcher{}, nil, Config{
		Root: root, InboxDir: "待整理", Rules: DefaultRules(),
		StuckThreshold: time.Hour,
		Now:            func() time.Time { return t0.Add(time.Minute) },
	})
	svc.checkStuckInInbox(ctx, []InboxEntry{{Path: p, Name: "某片.2020.1080p.mkv"}}, map[string]bool{p: true}, t0.Add(time.Minute))
	left, err := st.ListInboxFirstSeen(ctx)
	if err != nil {
		t.Fatalf("ListInboxFirstSeen: %v", err)
	}
	if _, ok := left[p]; ok {
		t.Fatalf("gone 条目应清理持久化首见行，got %+v", left)
	}
}
