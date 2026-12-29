// p115_pace_test.go Pacer 节流器测试：读/写最小间隔 + 抖动 + 共享实例语义。
package organize

import (
	"context"
	"testing"
	"time"
)

func TestPacerWaitReadGap(t *testing.T) {
	var sleeps []time.Duration
	now := time.Unix(1_700_000_000, 0)
	p := NewPacer(PacerConfig{
		MinReadGap:  time.Second,
		MinWriteGap: 3 * time.Second,
		Jitter:      0.2,
		Now:         func() time.Time { return now },
		Sleep:       func(ctx context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
	})
	ctx := context.Background()
	// 首次读不等待
	if err := p.Wait(ctx, false); err != nil {
		t.Fatalf("first read Wait: %v", err)
	}
	if len(sleeps) != 0 {
		t.Fatalf("first read should not sleep, got %v", sleeps)
	}
	// 第二次读：now 未推进 → 应等待 1s*(1+jitter)
	if err := p.Wait(ctx, false); err != nil {
		t.Fatalf("second read Wait: %v", err)
	}
	if len(sleeps) != 1 || sleeps[0] < time.Second || sleeps[0] > 1200*time.Millisecond {
		t.Fatalf("second read sleep = %v, want ~[1s, 1.2s]", sleeps)
	}
	// 写与读分别计时：首次写不等待，第二次写等待 3s*(1+jitter)
	if err := p.Wait(ctx, true); err != nil {
		t.Fatalf("first write Wait: %v", err)
	}
	if len(sleeps) != 1 {
		t.Fatalf("first write should not sleep, got %v", sleeps)
	}
	if err := p.Wait(ctx, true); err != nil {
		t.Fatalf("second write Wait: %v", err)
	}
	if len(sleeps) != 2 || sleeps[1] < 3*time.Second || sleeps[1] > 3600*time.Millisecond {
		t.Fatalf("second write sleep = %v, want ~[3s, 3.6s]", sleeps)
	}
}

func TestPacerWaitCtxCancel(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	p := NewPacer(PacerConfig{
		MinReadGap: time.Hour,
		Now:        func() time.Time { return now }, // 时间冻结 → 必须等满 1h
	})
	if err := p.Wait(ctx, false); err != nil {
		t.Fatalf("first Wait: %v", err)
	}
	cancel()
	if err := p.Wait(ctx, false); err == nil {
		t.Fatal("second Wait should fail with canceled ctx")
	}
}
