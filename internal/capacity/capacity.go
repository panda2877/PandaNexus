// Package capacity 实现 BR-9 容量与配额：115/夸克配额（低频缓存快照）、宿主盘占用与写入余量、
// 媒体库索引体积与条目数；读不到标「无信号源」，阈值告警（≥80% warning，≥90% critical）。
package capacity

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	alerter   health.Alerter
	mediaRoot string
	cfg       Config

	// mu 串行化 Snapshot：并发触发时不能两次都击穿到网盘（BR-R1）。
	mu sync.Mutex
	// lastQuota 是进程内短路缓存（target → 上次采集时刻）；判定仍以库里快照为准，重启不丢节奏。
	lastQuota map[string]time.Time
}

// NewService 构造容量服务。
func NewService(st *store.Store, p115, quark QuotaProvider, alerter health.Alerter, mediaRoot string, cfg Config) *Service {
	if cfg.QuotaTTL <= 0 {
		cfg.QuotaTTL = 30 * time.Minute
	}
	if cfg.WarnPercent <= 0 {
		cfg.WarnPercent = 80
	}
	if cfg.CriticalPercent <= 0 {
		cfg.CriticalPercent = 90
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{
		st: st, p115: p115, quark: quark, alerter: alerter, mediaRoot: mediaRoot, cfg: cfg,
		lastQuota: map[string]time.Time{},
	}
}

// Snapshot 采集全部容量项并落快照（配额按 TTL 缓存，未到期不重复调网盘）。
//
// TTL 口径（BR-R1，2026-12-31 修正）：判定以 capacity_snapshot 里该 target 最近一条的 captured_at 为准
// （进程重启不丢节奏）；**失败也计 TTL**——失败会落一条 signal=no_signal 快照，
// 在 TTL 窗口内不再重试，避免每次采集都打网盘接口触发风控。
// 未到期时把库里最近一条快照原样放进返回值（不重复落库）。
func (s *Service) Snapshot(ctx context.Context) ([]store.CapacitySnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []store.CapacitySnapshot
	now := s.cfg.Now()
	latest := s.latestByTarget(ctx)

	// 1) 网盘配额（低频 + 缓存）
	for _, item := range []struct {
		target string
		prov   QuotaProvider
	}{{Target115, s.p115}, {TargetQuark, s.quark}} {
		// TTL 未到期（进程内记忆或库里最近快照）→ 跳过调用，回填最近快照。
		if prev, ok := s.quotaCacheHit(ctx, item.target, now, latest); ok {
			if prev != nil {
				out = append(out, *prev)
			}
			continue
		}
		if item.prov == nil {
			snap := s.record(ctx, store.CapacitySnapshot{
				Target: item.target, Signal: SignalNoSignal, Source: "quota_api",
				Detail: "适配器未配置（无信号源）",
			})
			s.noteQuota(item.target, now)
			out = append(out, snap)
			continue
		}
		total, used, err := item.prov.Quota(ctx)
		if err != nil {
			// 失败同样落 no_signal 快照并计入 TTL（不写假 0 当作真实容量：展示层须按 signal 判定）。
			snap := s.record(ctx, store.CapacitySnapshot{
				Target: item.target, Signal: SignalNoSignal, Source: "quota_api",
				Detail: "配额读不到（无信号源）: " + err.Error(),
			})
			s.noteQuota(item.target, now)
			log.Printf("capacity: %s 配额读不到（无信号源，%s 内不重试）: %v", item.target, s.cfg.QuotaTTL, err)
			out = append(out, snap)
			continue
		}
		s.noteQuota(item.target, now)
		snap := store.CapacitySnapshot{
			Target: item.target, Total: total, Used: used, Free: total - used,
			Source: "quota_api", Signal: SignalOK,
		}
		snap = s.record(ctx, snap)
		s.checkQuotaThreshold(ctx, snap)
		out = append(out, snap)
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

// Loop 启动周期采集：启动后立即首采一次，然后每 interval 采一次；ctx 取消时优雅退出。
// 单轮失败只记日志，不 panic、不阻塞主流程。
func (s *Service) Loop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	run := func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("capacity: 采集轮次 panic（已恢复，下轮继续）: %v", r)
			}
		}()
		if _, err := s.Snapshot(ctx); err != nil {
			log.Printf("capacity: 容量采集失败: %v", err)
		}
	}
	run()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// latestByTarget 读库里每个 target 最近一条快照（按 target 建索引）。
func (s *Service) latestByTarget(ctx context.Context) map[string]store.CapacitySnapshot {
	out := map[string]store.CapacitySnapshot{}
	if s.st == nil {
		return out
	}
	list, err := s.st.LatestCapacity(ctx)
	if err != nil {
		return out
	}
	for _, c := range list {
		out[c.Target] = c
	}
	return out
}

// quotaCacheHit 判断某 target 是否还在配额 TTL 窗口内（先看进程内记忆，再看库里最新快照的 captured_at）。
// 命中时返回库里最近一条快照（可能为 nil：库不可用或尚无记录），调用方不重试网盘。
func (s *Service) quotaCacheHit(ctx context.Context, target string, now time.Time, latest map[string]store.CapacitySnapshot) (*store.CapacitySnapshot, bool) {
	if last, ok := s.lastQuota[target]; ok && now.Sub(last) < s.cfg.QuotaTTL {
		if prev, ok := latest[target]; ok {
			return &prev, true
		}
		return nil, true
	}
	prev, ok := latest[target]
	if !ok {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339, prev.CapturedAt)
	if err != nil {
		return nil, false // captured_at 解析不了 → 视为已到期，重新采集
	}
	if now.Sub(t) < s.cfg.QuotaTTL {
		s.lastQuota[target] = t
		return &prev, true
	}
	return nil, false
}

// noteQuota 记下本次配额采集时刻（进程内短路用）。
func (s *Service) noteQuota(target string, at time.Time) {
	s.lastQuota[target] = at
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
	if err := syscall.Statfs(root, &st); err != nil {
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

// checkDiskThreshold 宿主盘阈值告警：≥critical → critical，≥warn → warning，回落到 warn 下 → Resolve。
func (s *Service) checkDiskThreshold(ctx context.Context, snap store.CapacitySnapshot) {
	s.checkThreshold(ctx, snap, "capacity:"+TargetDisk, "宿主磁盘")
}

// checkQuotaThreshold 网盘配额阈值告警（BR-9.1/BR-9.2，与宿主盘同口径）：key = capacity:<target>。
// total<=0（含 no_signal 的 0 值快照）不告警也不判恢复。
func (s *Service) checkQuotaThreshold(ctx context.Context, snap store.CapacitySnapshot) {
	switch snap.Target {
	case Target115:
		s.checkThreshold(ctx, snap, "capacity:"+Target115, "115 配额")
	case TargetQuark:
		s.checkThreshold(ctx, snap, "capacity:"+TargetQuark, "夸克配额")
	}
}

// checkThreshold 是宿主盘与网盘配额共用的阈值判定（≥critical / ≥warn / 恢复）。
func (s *Service) checkThreshold(ctx context.Context, snap store.CapacitySnapshot, key, label string) {
	if s.alerter == nil || snap.Signal != SignalOK || snap.Total <= 0 {
		return
	}
	pct := float64(snap.Used) / float64(snap.Total) * 100
	switch {
	case pct >= s.cfg.CriticalPercent:
		_, _ = s.alerter.Raise(ctx, health.Alert{
			Level: health.LevelCritical, Key: key,
			Title:  label + "即将写满",
			Detail: fmt.Sprintf("已用 %.1f%%（剩余 %s）", pct, humanBytes(snap.Total-snap.Used)),
		})
	case pct >= s.cfg.WarnPercent:
		_, _ = s.alerter.Raise(ctx, health.Alert{
			Level: health.LevelWarning, Key: key,
			Title:  label + "占用偏高",
			Detail: fmt.Sprintf("已用 %.1f%%（剩余 %s）", pct, humanBytes(snap.Total-snap.Used)),
		})
	default:
		_, _ = s.alerter.Resolve(ctx, key, label+"占用恢复", fmt.Sprintf("已用 %.1f%%", pct))
	}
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
