package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/store"
)

// Config 是转存服务的可调参数（BR-2 §6：数值待 V-4/V-6 实测确定）。
type Config struct {
	Backoff          []time.Duration // 失败退避序列，默认 1/2/4/8 分钟
	MaxAttempts      int             // 最大尝试次数，默认 4
	MinWriteInterval time.Duration   // 写操作最小间隔（带随机抖动），默认 200ms
	PartSize         int             // 分片大小，默认 4MB（建议 4–8MB）
	QuarkTempDir     string          // 夸克中转目录，默认 /pandanexus-transfer
	Now              func() time.Time
}

// DefaultConfig 返回默认参数。
func DefaultConfig() Config {
	return Config{
		Backoff:          []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute},
		MaxAttempts:      4,
		MinWriteInterval: 200 * time.Millisecond,
		PartSize:         4 << 20,
		QuarkTempDir:     "/pandanexus-transfer",
		Now:              time.Now,
	}
}

func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if len(c.Backoff) == 0 {
		c.Backoff = d.Backoff
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = d.MaxAttempts
	}
	if c.PartSize <= 0 {
		c.PartSize = d.PartSize
	}
	if c.QuarkTempDir == "" {
		c.QuarkTempDir = d.QuarkTempDir
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Service 执行转存与跨盘复制（BR-2）。
type Service struct {
	st    *store.Store
	p115  P115
	quark Quark
	dl    Downloader
	cred  *CredStore
	cfg   Config

	writeMu sync.Mutex  // 全局单并发写 worker（BR-2 §6）
	readSem chan struct{} // 只读并发上限 2
}

// NewService 构造服务。
func NewService(st *store.Store, p115 P115, quark Quark, dl Downloader, cred *CredStore, cfg Config) *Service {
	cfg.applyDefaults()
	return &Service{
		st: st, p115: p115, quark: quark, dl: dl, cred: cred, cfg: cfg,
		readSem: make(chan struct{}, 2),
	}
}

// NormalizeShareURL 规范化分享链接（幂等键用）：去空白、host 小写、去尾部斜杠。
func NormalizeShareURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// IdemKey 生成幂等键：sha256(share_url_norm + target_dir)（BR-2 §5）。
func IdemKey(shareURL, targetDir string) string {
	h := sha256.Sum256([]byte(NormalizeShareURL(shareURL) + "|" + strings.TrimRight(targetDir, "/")))
	return hex.EncodeToString(h[:])
}

// Submit 提交一个转存任务（幂等：重复提交返回既有任务，created=false）。
func (s *Service) Submit(ctx context.Context, shareURL, targetDir, kind string) (store.TransferTask, bool, error) {
	if strings.TrimSpace(shareURL) == "" {
		return store.TransferTask{}, false, errors.New("transfer: share_url 不能为空")
	}
	if strings.TrimSpace(targetDir) == "" {
		return store.TransferTask{}, false, errors.New("transfer: target_dir 不能为空")
	}
	if kind == "" {
		kind = "share"
	}
	return s.st.CreateTransferTaskIfAbsent(ctx, store.TransferTask{
		IdemKey:   IdemKey(shareURL, targetDir),
		Kind:      kind,
		State:     store.TransferPending,
		ShareURL:  shareURL,
		TargetDir: targetDir,
	})
}

// RunOnce 处理所有待执行任务（全局单写，串行）。
// 返回处理的任务数。
func (s *Service) RunOnce(ctx context.Context) (int, error) {
	tasks, err := s.st.ListTransferTasksByState(ctx, store.TransferPending, store.TransferFailed)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, t := range tasks {
		select {
		case <-ctx.Done():
			return processed, ctx.Err()
		default:
		}
		if t.State == store.TransferFailed && !s.retryDue(t) {
			continue
		}
		if t.Attempts >= s.cfg.MaxAttempts {
			continue
		}
		if err := s.processOne(ctx, t); err != nil {
			// 单个任务的失败不阻断其他任务（BR-2.8）
			continue
		}
		processed++
	}
	return processed, nil
}

func (s *Service) retryDue(t store.TransferTask) bool {
	if len(s.cfg.Backoff) == 0 || t.Attempts == 0 {
		return true
	}
	idx := t.Attempts - 1
	if idx >= len(s.cfg.Backoff) {
		idx = len(s.cfg.Backoff) - 1
	}
	updated, err := time.Parse(time.RFC3339, t.UpdatedAt)
	if err != nil {
		return true
	}
	return !s.cfg.Now().Before(updated.Add(s.cfg.Backoff[idx]))
}

func (s *Service) processOne(ctx context.Context, t store.TransferTask) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	start := s.cfg.Now()
	if err := s.sleepJitter(ctx); err != nil {
		return err
	}

	t.Attempts++
	t.State = store.TransferResolving
	t.FailureReason, t.RawError = "", ""
	_ = s.st.UpdateTransferTask(ctx, t)

	var runErr error
	if t.Kind == "crosspan" {
		runErr = s.runCrossPan(ctx, &t)
	} else {
		runErr = s.runShare(ctx, &t)
	}

	if runErr == nil {
		t.State = store.TransferVerifying
		_ = s.st.UpdateTransferTask(ctx, t)
		t.State = store.TransferDone
	} else {
		f := ClassifyError(0, "", runErr)
		t.RawError = runErr.Error()
		switch f.Kind {
		case FailAuthInvalid:
			t.State = store.TransferAuthInvalid
			t.FailureReason = "需重新授权"
			s.markCredential(ctx, "p115", storeCredAuthInvalid)
		case FailRateLimit:
			t.State = store.TransferRateLimited
			t.FailureReason = "触发风控，已停该账号任务"
			s.markCredential(ctx, "p115", "rate_limited")
		case FailNotFound:
			t.State = store.TransferFailed
			t.FailureReason = "资源不存在或已删除"
		case FailConflict:
			t.State = store.TransferDone
			t.FailureReason = "目标已存在，跳过"
		default:
			t.State = store.TransferFailed
			t.FailureReason = "转存失败，可重试"
		}
	}
	t.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
	return s.st.UpdateTransferTask(ctx, t)
}

const storeCredAuthInvalid = "auth_invalid"

func (s *Service) markCredential(ctx context.Context, name, status string) {
	if s.cred != nil {
		_ = s.cred.SetStatus(ctx, name, status)
	}
}

// sleepJitter 写操作之间的随机抖动间隔（BR-2 §6）。
func (s *Service) sleepJitter(ctx context.Context) error {
	if s.cfg.MinWriteInterval <= 0 {
		return nil
	}
	half := s.cfg.MinWriteInterval / 2
	d := s.cfg.MinWriteInterval - half + time.Duration(rand.Int63n(int64(half)+1))
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// runShare 处理「分享转存到 115 待整理目录」（BR-2 §3）。
func (s *Service) runShare(ctx context.Context, t *store.TransferTask) error {
	if s.p115 == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("115 适配器未配置")}
	}
	// 查目标目录是否已有同名项（查重）→ 有则标 skipped（BR-2 §3 / §5）。
	if existing, err := s.p115.List(ctx, t.TargetDir); err == nil && len(existing) > 0 {
		saved := false
		for _, name := range existing {
			if strings.Contains(name, shareMarker(t.ShareURL)) {
				saved = true
				break
			}
		}
		if saved {
			return nil
		}
	}
	t.State = store.TransferTransferring
	_ = s.st.UpdateTransferTask(ctx, *t)
	if err := s.p115.SaveShare(ctx, t.ShareURL, t.TargetDir); err != nil {
		return err
	}
	// 校验目标目录可读（verify）。
	if _, err := s.p115.List(ctx, t.TargetDir); err != nil {
		return err
	}
	return nil
}

func shareMarker(raw string) string {
	n := NormalizeShareURL(raw)
	if len(n) > 12 {
		n = n[len(n)-12:]
	}
	return n
}

// runCrossPan 处理夸克→115 跨盘复制（BR-2 §4）。
func (s *Service) runCrossPan(ctx context.Context, t *store.TransferTask) error {
	if s.p115 == nil || s.quark == nil || s.dl == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("跨盘复制适配器未配置")}
	}
	tempDir := s.cfg.QuarkTempDir
	files, err := s.quark.SaveShare(ctx, t.ShareURL, tempDir)
	if err != nil {
		return err
	}
	t.State = store.TransferTransferring
	_ = s.st.UpdateTransferTask(ctx, *t)

	// 建立子任务（幂等：已有子任务则复用其进度）。
	existing, err := s.st.ListTransferSubtasks(ctx, t.ID)
	if err != nil {
		return err
	}
	byPath := map[string]store.TransferSubtask{}
	for _, st := range existing {
		byPath[st.FilePath] = st
	}
	var subs []store.TransferSubtask
	for _, f := range files {
		if sub, ok := byPath[f.Path]; ok {
			sub.Size = f.Size
			subs = append(subs, sub)
			continue
		}
		totalParts := 1
		if f.Size > 0 {
			totalParts = int((f.Size + int64(s.cfg.PartSize) - 1) / int64(s.cfg.PartSize))
		}
		sub := store.TransferSubtask{TaskID: t.ID, FilePath: f.Path, Size: f.Size, TotalParts: totalParts, State: "pending"}
		id, err := s.st.UpsertTransferSubtask(ctx, sub)
		if err != nil {
			return err
		}
		sub.ID = id
		subs = append(subs, sub)
	}

	// 每个文件独立处理：失败只标该文件，不影响其余文件（BR-2.8）。
	var firstErr error
	failed := 0
	for i := range subs {
		sub := &subs[i]
		if sub.State == "done" || sub.State == "skipped" {
			continue
		}
		if err := s.transferFile(ctx, sub); err != nil {
			sub.State = "failed"
			sub.Reason = err.Error()
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
		if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
			return err
		}
	}

	// 批次结束清理夸克临时副本（清理失败留记录，不算批次失败）。
	if failed == 0 {
		if derr := s.quark.Delete(ctx, tempDir); derr != nil {
			t.RawError = "清理夸克中转目录失败: " + derr.Error()
		}
		return nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("部分文件失败（%d/%d）", failed, len(subs))
	}
	return &Failure{Kind: FailUnknown, Err: firstErr}
}

func (s *Service) transferFile(ctx context.Context, sub *store.TransferSubtask) error {
	link, err := s.quark.DownloadURL(ctx, sub.FilePath)
	if err != nil {
		return err
	}
	data, err := s.dl(ctx, link)
	if err != nil {
		return err
	}
	if sub.Size == 0 {
		sub.Size = int64(len(data))
		sub.TotalParts = int((sub.Size + int64(s.cfg.PartSize) - 1) / int64(s.cfg.PartSize))
	}
	totalParts := sub.TotalParts
	if totalParts <= 0 {
		totalParts = 1
	}
	targetPath := strings.TrimRight(s.cfg.QuarkTempDir, "/") + "/" + sub.FilePath
	_ = targetPath

	for part := sub.UploadedParts; part < totalParts; part++ {
		lo := part * s.cfg.PartSize
		hi := lo + s.cfg.PartSize
		if hi > len(data) {
			hi = len(data)
		}
		if lo > len(data) {
			lo = len(data)
		}
		if err := s.p115.UploadPart(ctx, sub.FilePath, part+1, totalParts, data[lo:hi]); err != nil {
			return err
		}
		// 断点续传：每完成一片即落库（BR-2 §4）。
		sub.UploadedParts = part + 1
		if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
			return err
		}
	}
	ok, err := s.p115.VerifyUpload(ctx, sub.FilePath, int64(len(data)))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("verify: 大小/完整性校验不通过")
	}
	sub.State = "done"
	sub.Reason = ""
	return nil
}

// Retry 手动重试一个失败任务（清空 attempts 计数以便继续）。
func (s *Service) Retry(ctx context.Context, taskID int64) error {
	t, err := s.st.GetTransferTask(ctx, taskID)
	if err != nil {
		return err
	}
	t.State = store.TransferPending
	t.Attempts = 0
	t.FailureReason = ""
	t.RawError = ""
	return s.st.UpdateTransferTask(ctx, t)
}
