package capacity

import (
	"context"
	"log"
	"time"
)

// DefaultInterval 是容量采集默认周期（跟 BR-7 深探测节奏一致：10 分钟）。
const DefaultInterval = 10 * time.Minute

// Loop 周期采集容量快照：启动即采一次，之后每 interval 一次；ctx 取消时优雅退出。
// 单次采集失败只记日志、不 panic、不阻塞主流程（落库失败由 Snapshot 内部忽略并打日志）。
func (s *Service) Loop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultInterval
	}
	if ctx.Err() != nil {
		return
	}
	s.collectOnce(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ctx.Err() != nil {
				return
			}
			s.collectOnce(ctx)
		}
	}
}

func (s *Service) collectOnce(ctx context.Context) {
	snaps, err := s.Snapshot(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("capacity: 容量采集失败: %v", err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	for _, snap := range snaps {
		if snap.Target == TargetDisk && snap.Signal != SignalOK {
			log.Printf("capacity: 宿主磁盘无信号源: %s", snap.Detail)
		}
	}
}
