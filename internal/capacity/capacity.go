// Package capacity 实现 BR-9 容量与配额：115/夸克配额（低频缓存快照）、宿主盘占用与写入余量、
// 媒体库索引体积与条目数；读不到标「无信号源」，阈值告警（≥80% warning，≥90% critical）。
package capacity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// 目标名。
const (
	Target115   = "p115"
	TargetQuark = "quark"
	TargetDisk  = "host_disk"
	TargetIndex = "library_index"
)

// Signal 取值。
const (
	SignalOK       = "ok"
	SignalNoSignal = "no_signal"
)

// QuotaProvider 是网盘配额接口（走 BR-2 只读通道）。
type QuotaProvider interface {
	Quota(ctx context.Context) (total, used int64, err error)
}

// Config 是容量服务参数。
type Config struct {
	QuotaTTL        time.Duration // 配额缓存周期，默认 30 分钟
	WarnPercent     float64       // 80
	CriticalPercent float64       // 90
	Now             func() time.Time
}

// Service 是容量服务。
type Service struct {
	st        *store.Store
	p115      QuotaProvider
	quark     QuotaProvider
	alerter   *health.Manager
	mediaRoot string
	cfg       Config

	// snapMu 串行化 Snapshot（采集循环与手动触发不会并发重复调网盘）。
	snapMu sync.Mutex
	// mu 保护 lastQuota（st 不可用/写库失败时的内存兜底缓存）。
	mu        sync.Mutex
	lastQuota map[string]time.Time
	// statfs 可注入（测试用），生产默认 syscall.Statfs。
	statfs func(path string, buf *syscall.Statfs_t) error
}

// NewService 构造容量服务。
func NewService(st *store.Store, p115, quark QuotaProvider, alerter *health.Manager, mediaRoot string, cfg Config) *Service {
	if cfg.QuotaTTL <= 0 {
		cfg.QuotaTTL = 30 * time.Minute
	}
	if cfg.WarnPercent == 0 {
		cfg.WarnPercent = 80
	}
	if cfg.CriticalPercent == 0 {
		cfg.CriticalPercent = 90
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{
		st: st, p115: p115, quark: quark, alerter: alerter, mediaRoot: mediaRoot, cfg: cfg,
		lastQuota: map[string]time.Time{},
		statfs:    syscall.Statfs,
	}
}

// Snapshot 采集全部容量项并落快照（配额按 TTL 缓存，未到期不重复调网盘）。
func (s *Service) Snapshot(ctx context.Context) ([]store.CapacitySnapshot, error) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()

	var out []store.CapacitySnapshot
	now := s.cfg.Now()
	// 配额 TTL 以快照表最近一条该目标的 captured_at 为准（进程重启不打断缓存节奏，BR-R1）；
	// 快照表不可用/写库失败时以内存 lastQuota 兜底。
	captured := s.latestQuotaCaptured(ctx)

	// 1) 网盘配额（低频 + 缓存）
	for _, item := range []struct {
		target string
		prov   QuotaProvider
	}{{Target115, s.p115}, {TargetQuark, s.quark}} {
		if item.prov == nil {
			out = append(out, s.record(ctx, store.CapacitySnapshot{
				Target: item.target, Signal: SignalNoSignal, Source: "quota_api",
				Detail: "适配器未配置（无信号源）",
			}))
			continue
		}
		if last, ok := captured[item.target]; ok && now.Sub(last) < s.cfg.QuotaTTL {
			continue // 缓存未到期，跳过本次调用（BR-R1）
		}
		total, used, err := item.prov.Quota(ctx)
		if err != nil {
			out = append(out, s.record(ctx, store.CapacitySnapshot{
				Target: item.target, Signal: SignalNoSignal, Source: "quota_api",
				Detail: "配额读不到（无信号源）: " + err.Error(),
			}))
			continue
		}
		s.mu.Lock()
		s.lastQuota[item.target] = now
		s.mu.Unlock()
		snap := store.CapacitySnapshot{
			Target: item.target, Total: total, Used: used, Free: total - used,
			Source: "quota_api", Signal: SignalOK,
		}
		out = append(out, s.record(ctx, snap))
	}

	// 2) 宿主盘
	disk, err := s.diskSnapshot(ctx)
	if err != nil {
		out = append(out, s.record(ctx, store.CapacitySnapshot{
			Target: TargetDisk, Signal: SignalNoSignal, Source: "statfs", Detail: err.Error(),
		}))
	} else {
		out = append(out, s.record(ctx, disk))
		s.checkDiskThreshold(ctx, disk)
	}

	// 3) 媒体库索引体积与条目数
	if idx, err := s.indexSnapshot(ctx); err == nil {
		out = append(out, s.record(ctx, idx))
	} else {
		out = append(out, s.record(ctx, store.CapacitySnapshot{
			Target: TargetIndex, Signal: SignalNoSignal, Source: "media_walk", Detail: err.Error(),
		}))
	}
	return out, nil
}

// latestQuotaCaptured 返回各目标最近一次配额快照的采集时间：优先取快照表（重启持久），
// 并用内存 lastQuota 兜底（st 为空或写库失败时）。
func (s *Service) latestQuotaCaptured(ctx context.Context) map[string]time.Time {
	out := map[string]time.Time{}
	if s.st != nil {
		if snaps, err := s.st.LatestCapacity(ctx); err == nil {
			for _, snap := range snaps {
				t, err := time.Parse(time.RFC3339, snap.CapturedAt)
				if err != nil {
					continue
				}
				out[snap.Target] = t
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for target, t := range s.lastQuota {
		if cur, ok := out[target]; !ok || t.After(cur) {
			out[target] = t
		}
	}
	return out
}

func (s *Service) record(ctx context.Context, snap store.CapacitySnapshot) store.CapacitySnapshot {
	if snap.CapturedAt == "" {
		snap.CapturedAt = s.cfg.Now().UTC().Format(time.RFC3339)
	}
	if s.st != nil {
		_ = s.st.InsertCapacitySnapshot(ctx, snap)
	}
	return snap
}

// diskSnapshot 读取宿主磁盘占用与写入余量（BR-9.3）。
func (s *Service) diskSnapshot(_ context.Context) (store.CapacitySnapshot, error) {
	root := s.mediaRoot
	if root == "" {
		root = "."
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return store.CapacitySnapshot{}, err
	}
	var st syscall.Statfs_t
	statfs := s.statfs
	if statfs == nil {
		statfs = syscall.Statfs
	}
	if err := statfs(root, &st); err != nil {
		return store.CapacitySnapshot{}, err
	}
	bs := uint64(st.Bsize)
	total := int64(st.Blocks * bs)
	free := int64(st.Bavail * bs)
	used := total - int64(st.Bfree*bs)
	return store.CapacitySnapshot{
		Target: TargetDisk, Total: total, Used: used, Free: free,
		Source: "statfs:" + root, Signal: SignalOK,
		Detail: fmt.Sprintf("写入余量 %s", humanBytes(free)),
	}, nil
}

func (s *Service) checkDiskThreshold(ctx context.Context, snap store.CapacitySnapshot) {
	if snap.Total <= 0 || s.alerter == nil {
		return
	}
	pct := float64(snap.Used) / float64(snap.Total) * 100
	key := "capacity:host_disk"
	switch {
	case pct >= s.cfg.CriticalPercent:
		s.raiseDisk(ctx, key, health.LevelCritical, "宿主磁盘即将写满", pct, snap.Free)
	case pct >= s.cfg.WarnPercent:
		s.raiseDisk(ctx, key, health.LevelWarning, "宿主磁盘占用偏高", pct, snap.Free)
	default:
		_, _ = s.alerter.Resolve(ctx, key, "宿主磁盘占用恢复", fmt.Sprintf("已用 %.1f%%", pct))
	}
}

// raiseDisk 上报磁盘阈值告警；同键已 open 但级别变化（warning↔critical）时先关闭再按新级别重报，
// 避免 Manager 按去重键吞掉级别升级（BR-7.8 去重不丢升/降级）。
func (s *Service) raiseDisk(ctx context.Context, key, level, title string, pct float64, free int64) {
	detail := fmt.Sprintf("已用 %.1f%%（剩余 %s）", pct, humanBytes(free))
	if s.st != nil {
		if cur, err := s.st.GetAlertState(ctx, key); err == nil && cur.State == "open" && cur.Level != level {
			_, _ = s.alerter.Resolve(ctx, key, "宿主磁盘告警级别调整", detail)
		}
	}
	_, _ = s.alerter.Raise(ctx, health.Alert{Level: level, Key: key, Title: title, Detail: detail})
}

// indexSnapshot 统计媒体库索引体积与条目数（BR-9.4，低频扫盘）。
func (s *Service) indexSnapshot(_ context.Context) (store.CapacitySnapshot, error) {
	if s.mediaRoot == "" {
		return store.CapacitySnapshot{}, errors.New("媒体库根未配置")
	}
	if _, err := os.Stat(s.mediaRoot); err != nil {
		return store.CapacitySnapshot{}, err
	}
	var strmCount, files int64
	var bytes int64
	err := filepath.Walk(s.mediaRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		files++
		bytes += info.Size()
		if filepath.Ext(p) == ".strm" {
			strmCount++
		}
		return nil
	})
	if err != nil {
		return store.CapacitySnapshot{}, err
	}
	return store.CapacitySnapshot{
		Target: TargetIndex, Total: bytes, Used: bytes, Free: 0,
		Source: "media_walk", Signal: SignalOK,
		Detail: fmt.Sprintf("文件 %d 个，strm %d 个，占用 %s", files, strmCount, humanBytes(bytes)),
	}, nil
}

// Latest 返回各目标最近快照（供 API/页面展示）。
func (s *Service) Latest(ctx context.Context) ([]store.CapacitySnapshot, error) {
	if s.st == nil {
		return nil, nil
	}
	return s.st.LatestCapacity(ctx)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
