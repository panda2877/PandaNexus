package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/store"
)

// Config 是转存服务的可调参数（BR-2 §6：115 风控保守值，非官方阈值）。
type Config struct {
	Backoff           []time.Duration // 失败退避序列，默认 1/2/4/8 分钟
	MaxAttempts       int             // 最大尝试次数，默认 4
	MinWriteInterval  time.Duration   // 写操作最小间隔（单并发 + 随机抖动），默认 3s（相邻写 ≥3s）
	MinReadGap        time.Duration   // 只读业务请求最小间隔，默认 1s（≤1 req/s）
	ReadConcurrency   int             // 只读并发上限（列目录等），默认 1（同时在途仅 1）
	PartSize          int             // 分片大小，默认 4MB（建议 4–8MB）
	QuarkTempDir      string          // 夸克中转目录，默认 /pandanexus-transfer
	BaiduTempDir      string          // 百度中转目录，默认 /pandanexus-baidu-transfer
	P115OrganizeCID   string          // 115 待整理目录 cid（云离线 wp_path_id），默认 "0"
	StagingDir        string          // >5GiB 大文件（115 分片上传）暂存目录，默认 os.TempDir()/pandanexus-staging
	SimpleUploadLimit int64           // 115 极简上传单请求上限，默认 5GiB（超过走 4.0 秒传/分片路径；测试可调小）
	PollInterval      time.Duration   // 常驻 worker 轮询间隔，默认 30s
	// StaleTransferAfter 是「执行中」任务（resolving/transferring）被判定为中断可恢复的阈值：
	// 超过该时间没有进度落库（每下载一片会刷新 updated_at）则复位为 pending 重新执行。
	StaleTransferAfter time.Duration
	Now                func() time.Time
	// OnCompleted 是 BR-3 主触发——转存完成事件回调：任务最终态落库为 TransferDone 或
	// TransferSkipped 且最后一次 UpdateTransferTask 成功后调用（不改变任务状态与返回值）。
	OnCompleted func(ctx context.Context, t store.TransferTask)
}

// DefaultConfig 返回默认参数。
func DefaultConfig() Config {
	return Config{
		Backoff:            []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute},
		MaxAttempts:        4,
		MinWriteInterval:   3 * time.Second,
		MinReadGap:         time.Second,
		ReadConcurrency:    1,
		PartSize:           4 << 20,
		QuarkTempDir:       "/pandanexus-transfer",
		BaiduTempDir:       "/pandanexus-baidu-transfer",
		P115OrganizeCID:    "0",
		StagingDir:         filepath.Join(os.TempDir(), "pandanexus-staging"),
		SimpleUploadLimit:  maxSimpleUploadSize,
		PollInterval:       30 * time.Second,
		StaleTransferAfter: 15 * time.Minute,
		Now:                time.Now,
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
	if c.MinWriteInterval <= 0 {
		c.MinWriteInterval = d.MinWriteInterval
	}
	if c.MinReadGap <= 0 {
		c.MinReadGap = d.MinReadGap
	}
	if c.ReadConcurrency <= 0 {
		c.ReadConcurrency = d.ReadConcurrency
	}
	if c.PartSize <= 0 {
		c.PartSize = d.PartSize
	}
	if c.QuarkTempDir == "" {
		c.QuarkTempDir = d.QuarkTempDir
	}
	if c.BaiduTempDir == "" {
		c.BaiduTempDir = d.BaiduTempDir
	}
	if c.P115OrganizeCID == "" {
		c.P115OrganizeCID = d.P115OrganizeCID
	}
	if c.StagingDir == "" {
		c.StagingDir = d.StagingDir
	}
	if c.SimpleUploadLimit <= 0 {
		c.SimpleUploadLimit = d.SimpleUploadLimit
	}
	if c.PollInterval <= 0 {
		c.PollInterval = d.PollInterval
	}
	if c.StaleTransferAfter <= 0 {
		c.StaleTransferAfter = d.StaleTransferAfter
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
	baidu Baidu
	dl    Downloader
	cred  *CredStore
	cfg   Config

	taskMu  sync.Mutex         // 全局单 worker：同一时刻只处理一个任务（BR-2 §6）
	write   *ratelimit.Limiter // 网盘写操作：单并发 + 间隔抖动 + 失败退避
	read    *ratelimit.Limiter // 网盘只读业务请求：单并发 + 最小间隔（≤1 req/s）
	readSem chan struct{}      // 只读并发上限（BR-2 §6）
}

// NewService 构造服务（不带百度适配器；百度跨盘任务按未配置失败）。
func NewService(st *store.Store, p115 P115, quark Quark, dl Downloader, cred *CredStore, cfg Config) *Service {
	return newServiceWithBaidu(st, p115, quark, nil, dl, cred, cfg)
}

// NewServiceWithBaidu 构造服务（带百度适配器，百度分享→115 跨盘复制用）。
func NewServiceWithBaidu(st *store.Store, p115 P115, quark Quark, baidu Baidu, dl Downloader, cred *CredStore, cfg Config) *Service {
	return newServiceWithBaidu(st, p115, quark, baidu, dl, cred, cfg)
}

func newServiceWithBaidu(st *store.Store, p115 P115, quark Quark, baidu Baidu, dl Downloader, cred *CredStore, cfg Config) *Service {
	cfg.applyDefaults()
	// 长时间退避由任务级 next_retry（Backoff）承担；这里只做单并发 + 请求间隔，
	// 避免失败后在 worker 线程里 sleep 几分钟阻塞其他任务。
	gapBase := cfg.MinWriteInterval
	if gapBase < time.Millisecond {
		gapBase = time.Millisecond
	}
	return &Service{
		st: st, p115: p115, quark: quark, baidu: baidu, dl: dl, cred: cred, cfg: cfg,
		write: ratelimit.New(ratelimit.Config{
			MinGap:      cfg.MinWriteInterval,
			Jitter:      0.5,
			BackoffBase: gapBase,
			BackoffMax:  gapBase * 4,
		}),
		read: ratelimit.New(ratelimit.Config{
			MinGap:      cfg.MinReadGap,
			Jitter:      0.5,
			BackoffBase: cfg.MinReadGap,
			BackoffMax:  cfg.MinReadGap * 4,
		}),
		readSem: make(chan struct{}, cfg.ReadConcurrency),
	}
}

// NormalizeShareURL 规范化分享链接（幂等键用）：
//   - 去空白，host 小写并去前导 "www."，去 fragment 与尾斜杠；
//   - 从「?password= / ?pwd= / ?passcode=」与「提取码: xxxx」文本里抽出提取码，归一到 `norm|pwd=xxxx`。
func NormalizeShareURL(raw string) string {
	raw = strings.TrimSpace(raw)
	var pwd string
	if idx := strings.LastIndex(raw, "提取码"); idx >= 0 {
		rest := strings.TrimLeft(raw[idx+len("提取码"):], ":： \t")
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			pwd = strings.Trim(fields[0], "，,。;；()（）")
		}
		raw = strings.TrimSpace(raw[:idx])
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		base := strings.TrimRight(raw, "/")
		if pwd != "" {
			return base + "|pwd=" + pwd
		}
		return base
	}
	u.Host = strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	q := u.Query()
	for _, k := range []string{"password", "pwd", "passcode", "extractcode"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" && pwd == "" {
			pwd = v
		}
		q.Del(k)
	}
	u.RawQuery = q.Encode()
	base := strings.TrimRight(u.String(), "/")
	if pwd != "" {
		return base + "|pwd=" + pwd
	}
	return base
}

// IdemKey 生成幂等键：sha256(share_url_norm + "|" + target_dir)（BR-2 §5）。
func IdemKey(shareURL, targetDir string) string {
	h := sha256.Sum256([]byte(NormalizeShareURL(shareURL) + "|" + strings.TrimRight(targetDir, "/")))
	return hex.EncodeToString(h[:])
}

// Submit 提交一个转存任务（幂等：重复提交返回既有任务，created=false）。
// 百度分享链接自动路由到 baidu_crosspan（115 无法直接接收百度分享，只能走跨盘复制）。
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
	if netdisk.IsBaiduShare(shareURL) {
		kind = "baidu_crosspan"
	}
	if kind != "share" && kind != "crosspan" && kind != "baidu_crosspan" {
		return store.TransferTask{}, false, fmt.Errorf("transfer: 未知任务类型 %q", kind)
	}
	return s.st.CreateTransferTaskIfAbsent(ctx, store.TransferTask{
		IdemKey:   IdemKey(shareURL, targetDir),
		Kind:      kind,
		State:     store.TransferPending,
		ShareURL:  shareURL,
		TargetDir: targetDir,
	})
}

// Loop 是常驻 worker（BR-2 §7：状态全部落库，进程重启后从库恢复）。
// serve 启动时 go svc.Loop(ctx)；凭证状态为 auth_invalid / rate_limited 的账号其任务会被跳过。
func (s *Service) Loop(ctx context.Context) {
	iv := s.cfg.PollInterval
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if n, err := s.RunOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("transfer: 本轮执行出错: %v", err)
		} else if n > 0 {
			log.Printf("transfer: 本轮处理 %d 个任务", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce 处理所有待执行任务（全局单写，串行）。
// 返回处理的任务数。
func (s *Service) RunOnce(ctx context.Context) (int, error) {
	s.recoverStale(ctx)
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
		// BR-2 §1 / §6：账号凭据失效或被风控时，立即停该账号所有任务（不消耗重试次数）。
		if s.accountBlocked(ctx, t.Kind) {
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

// recoverStale 把超时无进度的「执行中」任务复位为 pending（进程被杀/重启导致的残留状态）。
func (s *Service) recoverStale(ctx context.Context) {
	now := s.cfg.Now()
	for _, st := range []string{store.TransferResolving, store.TransferTransferring} {
		tasks, err := s.st.ListTransferTasksByState(ctx, st)
		if err != nil {
			continue
		}
		for _, t := range tasks {
			updated, err := time.Parse(time.RFC3339, t.UpdatedAt)
			if err == nil && now.Sub(updated) < s.cfg.StaleTransferAfter {
				continue
			}
			t.State = store.TransferPending
			t.FailureReason = "上次执行中断，已自动恢复为待执行"
			_ = s.st.UpdateTransferTask(ctx, t)
		}
	}
}

// accountsFor 返回该任务类型涉及的账号。
func accountsFor(kind string) []string {
	switch kind {
	case "crosspan":
		return []string{"quark", "p115"}
	case "baidu_crosspan":
		return []string{"baidu", "p115"}
	}
	return []string{"p115"}
}

// accountBlocked 检查任务涉及的账号是否处于 auth_invalid / 风控冷却中（BR-2 §1 / §6）。
//
// 冷却状态持久化在 account_cooldown（进程重启不清零）：风控后按 60s→5m→15m→30m 阶梯升级，
// 冷却未到期前该账号所有任务跳过；到期后自动恢复为 ok，下一次成功任务清除升级档位。
func (s *Service) accountBlocked(ctx context.Context, kind string) bool {
	if s.cred == nil {
		return false
	}
	for _, name := range accountsFor(kind) {
		st, err := s.cred.Status(ctx, name)
		if err != nil {
			continue // 未绑定 → 交给适配器报 auth_invalid
		}
		if st == storeCredAuthInvalid {
			return true
		}
		if _, until, err := s.st.GetAccountCooldown(ctx, name); err == nil && !until.IsZero() {
			if s.cfg.Now().Before(until) {
				return true
			}
			if st == "rate_limited" {
				// 冷却已到期：自动恢复到 ok，允许下一轮任务（不手动解封）。
				_ = s.cred.SetStatus(ctx, name, "ok")
			}
		}
	}
	return false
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
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	start := s.cfg.Now()

	t.Attempts++
	t.State = store.TransferResolving
	t.FailureReason, t.RawError = "", ""
	_ = s.st.UpdateTransferTask(ctx, t)
	log.Printf("transfer: 任务 %d 开始（kind=%s attempts=%d）", t.ID, t.Kind, t.Attempts)

	var runErr error
	switch t.Kind {
	case "crosspan":
		runErr = s.runCrossPan(ctx, &t)
	case "baidu_crosspan":
		runErr = s.runBaiduCrossPan(ctx, &t)
	default:
		runErr = s.runShare(ctx, &t)
	}

	if runErr == nil {
		// skipped 由业务流程直接落定（目标已存在，BR-2 §3 / §5）。
		if t.State != store.TransferSkipped {
			t.State = store.TransferVerifying
			_ = s.st.UpdateTransferTask(ctx, t)
			t.State = store.TransferDone
			t.FailureReason = ""
		}
		s.clearCooldown(ctx, accountsFor(t.Kind))
	} else {
		f := ClassifyError(0, "", runErr)
		account := f.Account
		if account == "" {
			account = accountsFor(t.Kind)[0]
			if t.Kind != "crosspan" && t.Kind != "baidu_crosspan" {
				account = "p115"
			}
		}
		t.RawError = runErr.Error()
		switch f.Kind {
		case FailAuthInvalid:
			t.State = store.TransferAuthInvalid
			t.FailureReason = "需重新授权"
			s.markCredential(ctx, account, storeCredAuthInvalid)
		case FailRateLimit:
			t.State = store.TransferRateLimited
			t.FailureReason = "触发风控，已停该账号（冷却阶梯 60s/5m/15m/30m）"
			s.markRateLimited(ctx, account, f)
		case FailNotFound:
			t.State = store.TransferFailed
			t.FailureReason = "资源不存在或已删除"
		case FailConflict:
			t.State = store.TransferSkipped
			t.FailureReason = "目标已存在，跳过"
		case FailNotImplemented:
			t.State = store.TransferFailed
			t.FailureReason = "适配器接口待实测"
		default:
			t.State = store.TransferFailed
			if f.Write {
				// 写操作（转存/上传/删除）失败：结果未知，不自动重试，先核对远端再人工 Retry。
				t.Attempts = s.cfg.MaxAttempts
				t.FailureReason = "写操作结果未知，请先核对远端后手动重试"
			} else {
				t.FailureReason = "转存失败，可重试"
			}
		}
	}
	t.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
	// 终态落库必须成功：即使执行 ctx 已被取消（超时/停机），也用独立 ctx 写入，
	// 避免任务永远卡在 resolving/transferring。
	pctx, pcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer pcancel()
	err := s.st.UpdateTransferTask(pctx, t)
	log.Printf("transfer: 任务 %d 结束 state=%s elapsed=%s err=%v", t.ID, t.State, time.Duration(t.ElapsedMS)*time.Millisecond, runErr)
	if err == nil && (t.State == store.TransferDone || t.State == store.TransferSkipped) {
		s.notifyCompleted(pctx, t)
	}
	return err
}

// notifyCompleted 调用转存完成回调（panic 防护，不影响任务落库结果）。
func (s *Service) notifyCompleted(ctx context.Context, t store.TransferTask) {
	cb := s.cfg.OnCompleted
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("transfer: OnCompleted 回调 panic（已忽略）: %v", r)
		}
	}()
	cb(ctx, t)
}

const storeCredAuthInvalid = "auth_invalid"

func (s *Service) markCredential(ctx context.Context, name, status string) {
	if s.cred != nil {
		_ = s.cred.SetStatus(ctx, name, status)
	}
}

// markRateLimited 标记凭据 rate_limited 并升级持久化冷却档位（60s→5m→15m→30m）。
func (s *Service) markRateLimited(ctx context.Context, account string, f *Failure) {
	level, _, _ := s.st.GetAccountCooldown(ctx, account)
	next := level + 1
	if next > len(RateLimitCooldown) {
		next = len(RateLimitCooldown)
	}
	until := s.cfg.Now().Add(CooldownFor(next))
	_ = s.st.SetAccountCooldown(ctx, account, next, until)
	s.markCredential(ctx, account, "rate_limited")
	log.Printf("transfer: 账号 %s 触发风控（%s），冷却 %s（第 %d 档，至 %s）",
		account, f.Error(), CooldownFor(next), next, until.Format(time.RFC3339))
}

// clearCooldown 在任务成功（冷却已到期后正常完成）时清零升级档位，避免长期惩罚。
func (s *Service) clearCooldown(ctx context.Context, accounts []string) {
	for _, name := range accounts {
		level, until, err := s.st.GetAccountCooldown(ctx, name)
		if err != nil || level == 0 {
			continue
		}
		if until.IsZero() || !s.cfg.Now().Before(until) {
			_ = s.st.ClearAccountCooldown(ctx, name)
		}
	}
}

// doWrite 执行一次网盘写操作：全局单并发 + 间隔抖动 + 失败退避（BR-2 §6）。
// 返回的失败会被标记 Write=true（写操作结果未知，不自动重试）。
func (s *Service) doWrite(ctx context.Context, fn func() error) error {
	err := s.write.Do(ctx, fn)
	if err != nil {
		return MarkWrite(err)
	}
	return nil
}

// doRead 执行一次网盘只读操作：并发上限 ReadConcurrency（默认 1）+ 最小间隔（默认 1s，≤1 req/s）。
func (s *Service) doRead(ctx context.Context, fn func() error) error {
	select {
	case s.readSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.readSem }()
	return s.read.Do(ctx, fn)
}

func (s *Service) readList(ctx context.Context, dir string) ([]ShareFile, error) {
	var out []ShareFile
	err := s.doRead(ctx, func() error {
		var e error
		out, e = s.p115.List(ctx, dir)
		return e
	})
	return out, err
}

func (s *Service) readShareFiles(ctx context.Context, shareURL string) ([]ShareFile, error) {
	var out []ShareFile
	err := s.doRead(ctx, func() error {
		var e error
		out, e = s.p115.ShareFiles(ctx, shareURL)
		return e
	})
	return out, err
}

// entryKey 是查重键：名称 + 大小（大小未知时只比名称）。
func entryKey(name string, size int64) string {
	if size <= 0 {
		return name
	}
	return fmt.Sprintf("%s|%d", name, size)
}

func existingIndex(entries []ShareFile) map[string]bool {
	m := make(map[string]bool, len(entries)*2)
	for _, e := range entries {
		m[entryKey(e.Path, e.Size)] = true
		if e.Size > 0 {
			m[e.Path] = true
		}
	}
	return m
}

// runShare 处理「分享转存到 115 待整理目录」（BR-2 §3）。
func (s *Service) runShare(ctx context.Context, t *store.TransferTask) error {
	if s.p115 == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("115 适配器未配置")}
	}
	// 1. 取分享详情（文件清单）。接口待实测（M-2）时降级：跳过查重直接转存。
	files, err := s.readShareFiles(ctx, t.ShareURL)
	if err != nil {
		if f := ClassifyError(0, "", err); f.Kind != FailNotImplemented {
			return WithAccount(err, "p115")
		}
		files = nil
	}
	// 2. 查 115 目标「待整理目录」是否已有同名项（名称+大小）→ 全部已存在则标 skipped。
	existing, lerr := s.readList(ctx, t.TargetDir)
	if lerr != nil {
		if f := ClassifyError(0, "", lerr); f.Kind != FailNotImplemented {
			return WithAccount(lerr, "p115")
		}
		existing = nil
	}
	if len(files) > 0 && len(existing) > 0 {
		idx := existingIndex(existing)
		all := true
		for _, f := range files {
			if !idx[entryKey(path.Base(f.Path), f.Size)] {
				all = false
				break
			}
		}
		if all {
			t.State = store.TransferSkipped
			t.FailureReason = "目标已存在，跳过"
			return nil
		}
	}
	// 3. 调 115 转存接口（写操作，受全局限速）。
	t.State = store.TransferTransferring
	_ = s.st.UpdateTransferTask(ctx, *t)
	if err := s.doWrite(ctx, func() error { return s.p115.SaveShare(ctx, t.ShareURL, t.TargetDir) }); err != nil {
		return WithAccount(err, "p115")
	}
	// 4. 校验目标目录可读（verify）。
	if _, err := s.readList(ctx, t.TargetDir); err != nil {
		if f := ClassifyError(0, "", err); f.Kind != FailNotImplemented {
			return WithAccount(err, "p115")
		}
	}
	return nil
}

// runCrossPan 处理夸克→115 跨盘复制（BR-2 §4）。
func (s *Service) runCrossPan(ctx context.Context, t *store.TransferTask) error {
	if s.p115 == nil || s.quark == nil || s.dl == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("跨盘复制适配器未配置")}
	}
	// 每个任务用独立中转子目录（<QuarkTempDir>/task-<id>）：清理只删自己的子目录，
	// 不会误删并发任务的中转文件（BR-2 §4）。
	tempRel := taskTempRel(t.ID)
	tempDir := path.Join(s.cfg.QuarkTempDir, tempRel)
	// 已有子任务（上次执行过的重试）：直接沿用清单，不再向夸克中转目录重复转存
	// （否则会生成 水杉输入法(1) 之类的重复副本）。
	prev, err := s.st.ListTransferSubtasks(ctx, t.ID)
	if err != nil {
		return err
	}
	var files []ShareFile
	if len(prev) > 0 {
		for _, sub := range prev {
			files = append(files, ShareFile{Path: sub.FilePath, Size: sub.Size})
		}
	} else if err := s.doWrite(ctx, func() error {
		var e error
		files, e = s.quark.SaveShare(ctx, t.ShareURL, tempDir)
		return e
	}); err != nil {
		return WithAccount(err, "quark")
	}
	t.State = store.TransferTransferring
	_ = s.st.UpdateTransferTask(ctx, *t)

	// 115 目标目录已有项（查重：名称 + 大小，BR-2 §5）；目标目录尚不存在时视为空，
	// 上传时会自动建目录（UploadFile → EnsureDir）。
	existing := map[string]bool{}
	if entries, lerr := s.readList(ctx, t.TargetDir); lerr == nil {
		existing = existingIndex(entries)
	} else if f := ClassifyError(0, "", lerr); f.Kind != FailNotImplemented && f.Kind != FailNotFound {
		return WithAccount(lerr, "p115")
	}

	// 建立子任务（幂等：已有子任务则复用其进度）。
	byPath := map[string]store.TransferSubtask{}
	for _, sub := range prev {
		byPath[sub.FilePath] = sub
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
		// 跨盘查重：115 目标路径 + 大小已存在则跳过（BR-2 §5）。
		if existing[entryKey(path.Base(sub.FilePath), sub.Size)] {
			sub.State = "skipped"
			sub.Reason = "目标已存在，跳过"
			if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
				return err
			}
			continue
		}
		if err := s.transferFile(ctx, sub, t.TargetDir, tempRel); err != nil {
			sub.State = "failed"
			sub.Reason = err.Error()
			failed++
			log.Printf("transfer: 任务 %d 文件失败 %s: %v", t.ID, sub.FilePath, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
			return err
		}
	}

	// 批次结束清理本任务的中转子目录（只删自己，不动其他任务；清理失败留记录，不算批次失败）。
	if failed == 0 {
		if derr := s.doWrite(ctx, func() error { return s.quark.Delete(ctx, tempDir) }); derr != nil {
			t.RawError = "清理夸克中转目录失败: " + derr.Error()
		}
		return nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("部分文件失败（%d/%d）", failed, len(subs))
	}
	return &Failure{Kind: FailUnknown, Err: firstErr}
}

// taskTempRel 返回任务专属中转子目录名（相对 QuarkTempDir）。
func taskTempRel(taskID int64) string { return fmt.Sprintf("task-%d", taskID) }

// runBaiduCrossPan 处理百度分享→115 跨盘复制（BR-1 百度落地，2026-12-29）。
// 链路与夸克一致：分享转存到百度中转目录 → 逐文件取直链下载 → 上传 115 → 校验 → 清理中转目录。
// 复用夸克链路的子任务/断点/查重/限速机制，仅中转账号换为百度。
func (s *Service) runBaiduCrossPan(ctx context.Context, t *store.TransferTask) error {
	if s.p115 == nil || s.baidu == nil || s.dl == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("百度跨盘复制适配器未配置（需绑定百度 Cookie）")}
	}
	tempDir := s.cfg.BaiduTempDir
	// 已有子任务（上次执行过的重试）：直接沿用清单，不重复向中转目录转存。
	prev, err := s.st.ListTransferSubtasks(ctx, t.ID)
	if err != nil {
		return err
	}
	var files []ShareFile
	if len(prev) > 0 {
		for _, sub := range prev {
			files = append(files, ShareFile{Path: sub.FilePath, Size: sub.Size})
		}
	} else if err := s.doWrite(ctx, func() error {
		var e error
		files, e = s.baidu.SaveShare(ctx, t.ShareURL, tempDir)
		return e
	}); err != nil {
		return WithAccount(err, "baidu")
	}
	t.State = store.TransferTransferring
	_ = s.st.UpdateTransferTask(ctx, *t)

	// 115 目标目录已有项（查重：名称 + 大小）；目录不存在时视为空，上传时自动建。
	existing := map[string]bool{}
	if entries, lerr := s.readList(ctx, t.TargetDir); lerr == nil {
		existing = existingIndex(entries)
	} else if f := ClassifyError(0, "", lerr); f.Kind != FailNotImplemented && f.Kind != FailNotFound {
		return WithAccount(lerr, "p115")
	}

	// 建立子任务（幂等：已有子任务则复用其进度）。
	byPath := map[string]store.TransferSubtask{}
	for _, sub := range prev {
		byPath[sub.FilePath] = sub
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
		if existing[entryKey(path.Base(sub.FilePath), sub.Size)] {
			sub.State = "skipped"
			sub.Reason = "目标已存在，跳过"
			if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
				return err
			}
			continue
		}
		if err := s.transferBaiduFile(ctx, sub, t.TargetDir); err != nil {
			sub.State = "failed"
			sub.Reason = err.Error()
			failed++
			log.Printf("transfer: 任务 %d 百度文件失败 %s: %v", t.ID, sub.FilePath, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		if _, err := s.st.UpsertTransferSubtask(ctx, *sub); err != nil {
			return err
		}
	}

	// 批次结束清理百度中转副本（清理失败留记录，不算批次失败）。
	if failed == 0 {
		if derr := s.doWrite(ctx, func() error { return s.baidu.Delete(ctx, tempDir) }); derr != nil {
			t.RawError = "清理百度中转目录失败: " + derr.Error()
		}
		return nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("部分文件失败（%d/%d）", failed, len(subs))
	}
	return &Failure{Kind: FailUnknown, Err: firstErr}
}

// joinTarget 把 115 目标目录与相对路径拼成上传目标路径。
func joinTarget(targetDir, rel string) string {
	rel = strings.TrimLeft(rel, "/")
	if !strings.HasPrefix(targetDir, "/") {
		targetDir = "/" + targetDir
	}
	return path.Join(targetDir, rel)
}

// transferBaiduFile 把一个百度文件先按片下载、同时整文件上传到 115（百度跨盘链路，与 transferFile 同构）。
// 下载直链与所需请求头来自百度适配器（dlink 必须带 Cookie + 浏览器 UA）。
func (s *Service) transferBaiduFile(ctx context.Context, sub *store.TransferSubtask, targetDir string) error {
	targetPath := joinTarget(targetDir, sub.FilePath)
	log.Printf("transfer: 百度文件开始 %s（%d 字节）→ %s", sub.FilePath, sub.Size, targetPath)
	link, err := s.baidu.DownloadURL(ctx, sub.FilePath)
	if err != nil {
		return WithAccount(err, "baidu")
	}
	if s.dl == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("下载器未配置")}
	}
	size := sub.Size
	if size <= 0 {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("文件大小未知，无法走 115 整文件上传: %s", sub.FilePath)}
	}
	limit := s.cfg.SimpleUploadLimit
	if limit <= 0 {
		limit = maxSimpleUploadSize
	}
	if size > limit {
		return s.transferFileStaged(ctx, sub, targetPath, link, size, "baidu")
	}
	totalParts := int((size + int64(s.cfg.PartSize) - 1) / int64(s.cfg.PartSize))
	if totalParts <= 0 {
		totalParts = 1
	}
	if sub.TotalParts != totalParts {
		sub.TotalParts = totalParts
	}

	// 与 transferFile 相同的「分片下载 → 管道整文件上传 115」路径，账号归属换百度。
	pr, pw := io.Pipe()
	dlErr := make(chan error, 1)
	go func() {
		var derr error
		defer func() {
			if derr != nil {
				pw.CloseWithError(derr)
			} else {
				pw.Close()
			}
			dlErr <- derr
		}()
		for part := 0; part < totalParts; part++ {
			lo := int64(part) * int64(s.cfg.PartSize)
			length := int64(s.cfg.PartSize)
			if lo+length > size {
				length = size - lo
			}
			data, e := s.dl(ctx, link.URL, link.Headers, lo, length)
			if e != nil {
				derr = WithAccount(e, "baidu")
				return
			}
			if len(data) == 0 {
				derr = fmt.Errorf("download: 分片 %d 返回空数据", part+1)
				return
			}
			sub.UploadedParts = part + 1
			if _, e := s.st.UpsertTransferSubtask(ctx, *sub); e != nil {
				derr = e
				return
			}
			if _, e := pw.Write(data); e != nil {
				derr = e
				return
			}
		}
	}()

	uerr := s.doWrite(ctx, func() error {
		return s.p115.UploadFile(ctx, targetPath, size, pr)
	})
	_ = pr.CloseWithError(errors.New("上传已结束"))
	derr := <-dlErr
	if uerr != nil {
		return WithAccount(uerr, "p115")
	}
	if derr != nil {
		return derr
	}

	var ok bool
	if err := s.doRead(ctx, func() error {
		var e error
		ok, e = s.p115.VerifyUpload(ctx, targetPath, size)
		return e
	}); err != nil {
		return WithAccount(err, "p115")
	}
	if !ok {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("verify: 大小/完整性校验不通过 (%s, 期望 %d 字节)", targetPath, size)}
	}
	sub.State = "done"
	sub.Reason = ""
	return nil
}

// transferFile 把一个夸克文件先按片下载、同时整文件上传到 115（BR-2 §4）。
//
// 115 的极简上传路径（sampleinitupload + OSS 单请求，≤5GiB）要求一次提交完整内容，
// 所以这里用管道把下载分片和上传串起来（不整文件入内存）；下载片数落库作为进度。
func (s *Service) transferFile(ctx context.Context, sub *store.TransferSubtask, targetDir, tempRel string) error {
	targetPath := joinTarget(targetDir, sub.FilePath)
	log.Printf("transfer: 文件开始 %s（%d 字节）→ %s", sub.FilePath, sub.Size, targetPath)
	// 子任务路径相对任务中转子目录，取链时拼回 task-<id>/ 前缀。
	link, err := s.quark.DownloadURL(ctx, path.Join(tempRel, strings.TrimLeft(sub.FilePath, "/")))
	if err != nil {
		return WithAccount(err, "quark")
	}
	if s.dl == nil {
		return &Failure{Kind: FailUnknown, Err: errors.New("下载器未配置")}
	}

	size := sub.Size
	if size <= 0 {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("文件大小未知，无法走 115 整文件上传: %s", sub.FilePath)}
	}
	// >5GiB：115 极简路径（单请求 5GiB 上限）装不下，改走 4.0 正式协议（秒传预检 + OSS 分片），
	// 需要随机读本地暂存文件以算整文件 SHA-1，所以先完整下载到 StagingDir 再上传。
	limit := s.cfg.SimpleUploadLimit
	if limit <= 0 {
		limit = maxSimpleUploadSize
	}
	if size > limit {
		return s.transferFileStaged(ctx, sub, targetPath, link, size, "quark")
	}
	totalParts := int((size + int64(s.cfg.PartSize) - 1) / int64(s.cfg.PartSize))
	if totalParts <= 0 {
		totalParts = 1
	}
	if sub.TotalParts != totalParts {
		sub.TotalParts = totalParts
	}

	pr, pw := io.Pipe()
	dlErr := make(chan error, 1)
	go func() {
		var derr error
		defer func() {
			if derr != nil {
				pw.CloseWithError(derr)
			} else {
				pw.Close()
			}
			dlErr <- derr
		}()
		for part := 0; part < totalParts; part++ {
			lo := int64(part) * int64(s.cfg.PartSize)
			length := int64(s.cfg.PartSize)
			if lo+length > size {
				length = size - lo
			}
			data, e := s.dl(ctx, link.URL, link.Headers, lo, length)
			if e != nil {
				derr = WithAccount(e, "quark")
				return
			}
			if len(data) == 0 {
				derr = fmt.Errorf("download: 分片 %d 返回空数据", part+1)
				return
			}
			// 下载进度落库（BR-2 §4）：失败重试时可用于判断已下载量。
			sub.UploadedParts = part + 1
			if _, e := s.st.UpsertTransferSubtask(ctx, *sub); e != nil {
				derr = e
				return
			}
			if _, e := pw.Write(data); e != nil {
				derr = e
				return
			}
		}
	}()

	uerr := s.doWrite(ctx, func() error {
		return s.p115.UploadFile(ctx, targetPath, size, pr)
	})
	// 无论成败都关闭管道让下载协程退出，并等待其结束。
	_ = pr.CloseWithError(errors.New("上传已结束"))
	derr := <-dlErr
	if uerr != nil {
		return WithAccount(uerr, "p115")
	}
	if derr != nil {
		return derr
	}

	var ok bool
	if err := s.doRead(ctx, func() error {
		var e error
		ok, e = s.p115.VerifyUpload(ctx, targetPath, size)
		return e
	}); err != nil {
		return WithAccount(err, "p115")
	}
	if !ok {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("verify: 大小/完整性校验不通过 (%s, 期望 %d 字节)", targetPath, size)}
	}
	sub.State = "done"
	sub.Reason = ""
	return nil
}

// transferFileStaged 是 >5GiB 大文件的跨盘路径：分片下载 → 本地暂存文件 → 115 4.0 分片上传
// （UploadFileMultipart：秒传预检 + OSS sequential 分片 + 回调登记）→ 校验大小 → 删除暂存文件。
// account 用于错误归属（quark / baidu）。
func (s *Service) transferFileStaged(ctx context.Context, sub *store.TransferSubtask, targetPath string, link DownloadLink, size int64, account string) error {
	stagingDir := s.cfg.StagingDir
	if stagingDir == "" {
		stagingDir = DefaultConfig().StagingDir
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("创建暂存目录失败: %w", err)}
	}
	localPath := filepath.Join(stagingDir, fmt.Sprintf("task-%d-sub-%d.part", sub.TaskID, sub.ID))
	defer os.Remove(localPath)

	totalParts := int((size + int64(s.cfg.PartSize) - 1) / int64(s.cfg.PartSize))
	if totalParts <= 0 {
		totalParts = 1
	}
	if sub.TotalParts != totalParts {
		sub.TotalParts = totalParts
	}
	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("创建暂存文件失败: %w", err)}
	}
	var written int64
	for part := 0; part < totalParts; part++ {
		lo := int64(part) * int64(s.cfg.PartSize)
		length := int64(s.cfg.PartSize)
		if lo+length > size {
			length = size - lo
		}
		data, e := s.dl(ctx, link.URL, link.Headers, lo, length)
		if e != nil {
			_ = f.Close()
			return WithAccount(e, account)
		}
		if len(data) == 0 {
			_ = f.Close()
			return fmt.Errorf("download: 分片 %d 返回空数据", part+1)
		}
		if _, e := f.Write(data); e != nil {
			_ = f.Close()
			return &Failure{Kind: FailUnknown, Err: fmt.Errorf("写暂存文件失败: %w", e)}
		}
		written += int64(len(data))
		sub.UploadedParts = part + 1
		if _, e := s.st.UpsertTransferSubtask(ctx, *sub); e != nil {
			_ = f.Close()
			return e
		}
	}
	if err := f.Close(); err != nil {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("关闭暂存文件失败: %w", err)}
	}
	if written != size {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("下载大小 %d 与期望 %d 不一致", written, size)}
	}
	log.Printf("transfer: 暂存完成 %s（%d 字节）→ 115 分片上传", localPath, written)
	if err := s.doWrite(ctx, func() error {
		return s.p115.UploadFileMultipart(ctx, targetPath, localPath, size)
	}); err != nil {
		return WithAccount(err, "p115")
	}
	var ok bool
	if err := s.doRead(ctx, func() error {
		var e error
		ok, e = s.p115.VerifyUpload(ctx, targetPath, size)
		return e
	}); err != nil {
		return WithAccount(err, "p115")
	}
	if !ok {
		return &Failure{Kind: FailUnknown, Err: fmt.Errorf("verify: 大小/完整性校验不通过 (%s, 期望 %d 字节)", targetPath, size)}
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

// UnblockAccount 在用户重新授权/确认恢复后，把凭据状态复位为 ok 并清除冷却（BR-2 §1 / §6 人工恢复）。
func (s *Service) UnblockAccount(ctx context.Context, account string) error {
	_ = s.st.ClearAccountCooldown(ctx, account)
	if s.cred == nil {
		return nil
	}
	return s.cred.SetStatus(ctx, account, "ok")
}
