package transfer

import (
	"context"
	"testing"

	"pandanexus/internal/store"
)

func TestOnCompletedCalledOnceAfterDone(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{
		share:   []ShareFile{{Path: "a.mkv", Size: 10}},
		entries: map[string][]ShareFile{"/待整理": {}},
	}
	var got []store.TransferTask
	svc := newTestService(st, cred, p, nil, nil, func(cfg *Config) {
		cfg.OnCompleted = func(_ context.Context, task store.TransferTask) {
			got = append(got, task)
		}
	})
	tk, _, err := svc.Submit(ctx, "https://115.com/s/done", "/待整理", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	stored, _ := st.GetTransferTask(ctx, tk.ID)
	if stored.State != store.TransferDone {
		t.Fatalf("task state = %s (%s), want done", stored.State, stored.FailureReason)
	}
	if len(got) != 1 {
		t.Fatalf("OnCompleted calls = %d, want 1", len(got))
	}
	if got[0].ID != tk.ID || got[0].State != store.TransferDone {
		t.Fatalf("OnCompleted task = %+v, want id=%d state=done", got[0], tk.ID)
	}
	// 已完成任务再次 RunOnce 不应重复回调
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("OnCompleted calls after second RunOnce = %d, want 1", len(got))
	}
}

func TestOnCompletedCalledForSkipped(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{
		share:   []ShareFile{{Path: "a.mkv", Size: 10}},
		entries: map[string][]ShareFile{"/待整理": {{Path: "a.mkv", Size: 10}}},
	}
	var got []store.TransferTask
	svc := newTestService(st, cred, p, nil, nil, func(cfg *Config) {
		cfg.OnCompleted = func(_ context.Context, task store.TransferTask) {
			got = append(got, task)
		}
	})
	tk, _, err := svc.Submit(ctx, "https://115.com/s/skip", "/待整理", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(got) != 1 || got[0].ID != tk.ID || got[0].State != store.TransferSkipped {
		t.Fatalf("OnCompleted got = %+v, want once with skipped task id=%d", got, tk.ID)
	}
}
