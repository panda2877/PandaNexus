package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

type fakeP115 struct {
	entries   map[string][]ShareFile
	share     []ShareFile
	listErr   error
	shareErr  error
	saveErr   error
	uploadErr error
	saved     []string
	uploads   int
	files     map[string][]byte
	del       []string
	dirs      []string
}

func (p *fakeP115) List(_ context.Context, dir string) ([]ShareFile, error) {
	if p.listErr != nil {
		return nil, p.listErr
	}
	return p.entries[dir], nil
}
func (p *fakeP115) ShareFiles(_ context.Context, _ string) ([]ShareFile, error) {
	if p.shareErr != nil {
		return nil, p.shareErr
	}
	return p.share, nil
}
func (p *fakeP115) SaveShare(_ context.Context, shareURL, targetDir string) error {
	if p.saveErr != nil {
		return p.saveErr
	}
	p.saved = append(p.saved, shareURL+"→"+targetDir)
	return nil
}
func (p *fakeP115) UploadFile(_ context.Context, targetPath string, _ int64, r io.Reader) error {
	if p.uploadErr != nil {
		return p.uploadErr
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if p.files == nil {
		p.files = map[string][]byte{}
	}
	p.files[targetPath] = append(p.files[targetPath], data...)
	p.uploads++
	return nil
}
func (p *fakeP115) UploadFileMultipart(_ context.Context, targetPath, localPath string, size int64) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	if p.files == nil {
		p.files = map[string][]byte{}
	}
	p.files[targetPath] = data
	p.uploads++
	return nil
}
func (p *fakeP115) VerifyUpload(_ context.Context, targetPath string, size int64) (bool, error) {
	if p.files == nil {
		return false, nil
	}
	if size <= 0 {
		_, ok := p.files[targetPath]
		return ok, nil
	}
	return int64(len(p.files[targetPath])) == size, nil
}
func (p *fakeP115) Delete(_ context.Context, path string) error {
	p.del = append(p.del, path)
	return nil
}

func (p *fakeP115) Mkdir(_ context.Context, dir string) error {
	p.dirs = append(p.dirs, dir)
	return nil
}

type fakeQuark struct {
	files    []ShareFile
	saveErr  error
	deleted  []string
	saves    int
	download string
	saveDirs []string
	dlPaths  []string
}

func (q *fakeQuark) SaveShare(_ context.Context, _, dir string) ([]ShareFile, error) {
	if q.saveErr != nil {
		return nil, q.saveErr
	}
	q.saves++
	q.saveDirs = append(q.saveDirs, dir)
	return q.files, nil
}
func (q *fakeQuark) DownloadURL(_ context.Context, p string) (DownloadLink, error) {
	q.dlPaths = append(q.dlPaths, p)
	u := q.download
	if u == "" {
		u = "https://quark.invalid/" + p
	}
	return DownloadLink{URL: u, Headers: map[string]string{"Cookie": "c_test", "User-Agent": "quark-test-ua"}}, nil
}
func (q *fakeQuark) Delete(_ context.Context, dir string) error {
	q.deleted = append(q.deleted, dir)
	return nil
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func newTestCred(t *testing.T, st *store.Store) *CredStore {
	t.Helper()
	kr, err := LoadOrCreateKeyring(filepath.Join(t.TempDir(), "keyring"))
	if err != nil {
		t.Fatalf("keyring: %v", err)
	}
	cred := NewCredStore(kr, st)
	if err := cred.SetCookie(context.Background(), "p115", "UID=u_test; CID=c"); err != nil {
		t.Fatalf("set cookie: %v", err)
	}
	return cred
}

func newTestService(st *store.Store, cred *CredStore, p P115, q Quark, dl Downloader, tweak func(*Config)) *Service {
	cfg := DefaultConfig()
	cfg.MinWriteInterval = time.Millisecond
	cfg.MinReadGap = time.Millisecond
	cfg.PartSize = 4
	if tweak != nil {
		tweak(&cfg)
	}
	return NewService(st, p, q, dl, cred, cfg)
}

func sliceDownloader(data []byte) Downloader {
	return func(_ context.Context, _ string, _ map[string]string, off, length int64) ([]byte, error) {
		if off >= int64(len(data)) {
			return nil, nil
		}
		end := off + length
		if length <= 0 || end > int64(len(data)) {
			end = int64(len(data))
		}
		return data[off:end], nil
	}
}

func TestNormalizeShareURLAndIdemKey(t *testing.T) {
	a := NormalizeShareURL("https://WWW.115.com/s/sw123?password=ab12&foo=1#frag")
	b := NormalizeShareURL("https://115.com/s/sw123/?foo=1 提取码: ab12")
	if a != b {
		t.Fatalf("normalize 不一致: %q vs %q", a, b)
	}
	if a != "https://115.com/s/sw123?foo=1|pwd=ab12" {
		t.Fatalf("归一结果 unexpected: %q", a)
	}
	if IdemKey("https://115.com/s/sw123?password=ab12", "/待整理/") != IdemKey("https://115.com/s/sw123?password=ab12", "/待整理") {
		t.Fatalf("目标目录尾斜杠应归一")
	}
	if IdemKey("https://115.com/s/sw123?password=ab12", "/待整理") != IdemKey("https://115.com/s/sw123?password=ab12", "/待整理") {
		t.Fatalf("幂等键不稳定")
	}
}

func TestSubmitValidationAndIdempotency(t *testing.T) {
	st := newTestStore(t)
	p := &fakeP115{}
	svc := newTestService(st, nil, p, nil, nil, nil)
	ctx := context.Background()
	if _, _, err := svc.Submit(ctx, "", "/d", ""); err == nil {
		t.Fatal("空链接应报错")
	}
	if _, _, err := svc.Submit(ctx, "https://115.com/s/x", "", ""); err == nil {
		t.Fatal("空目标目录应报错")
	}
	if _, _, err := svc.Submit(ctx, "https://115.com/s/x", "/d", "weird"); err == nil {
		t.Fatal("未知类型应报错")
	}
	t1, created, err := svc.Submit(ctx, "https://115.com/s/x?password=ab12", "/d", "")
	if err != nil || !created {
		t.Fatalf("首次提交应创建: err=%v created=%v", err, created)
	}
	t2, created2, err := svc.Submit(ctx, "https://115.com/s/x 提取码: ab12", "/d/", "")
	if err != nil || created2 || t2.ID != t1.ID {
		t.Fatalf("重复提交应幂等返回既有任务: err=%v created=%v id=%d/%d", err, created2, t2.ID, t1.ID)
	}
}

func TestShareDedupSkipsExisting(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{
		share:   []ShareFile{{Path: "a.mkv", Size: 10}},
		entries: map[string][]ShareFile{"/待整理": {{Path: "a.mkv", Size: 10}}},
	}
	svc := newTestService(st, cred, p, nil, nil, nil)
	tk, _, _ := svc.Submit(ctx, "https://115.com/s/dup", "/待整理", "")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetTransferTask(ctx, tk.ID)
	if got.State != store.TransferSkipped {
		t.Fatalf("目标已存在应 skipped, got %s (%s)", got.State, got.FailureReason)
	}
	if len(p.saved) != 0 {
		t.Fatalf("已存在不应再调转存: %v", p.saved)
	}
}

func TestShareNotImplementedDegradesToTransferAttempt(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	// ShareFiles / List 未实测 → 降级跳过查重，直接 SaveShare。
	p := &fakeP115{shareErr: NotImplemented("share detail"), listErr: NotImplemented("list"), saveErr: NotImplemented("save")}
	svc := newTestService(st, cred, p, nil, nil, nil)
	tk, _, _ := svc.Submit(ctx, "https://115.com/s/ni", "/待整理", "")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetTransferTask(ctx, tk.ID)
	if got.State != store.TransferFailed || got.FailureReason != "适配器接口待实测" {
		t.Fatalf("未实测接口应落 failed/适配器接口待实测, got %s/%s", got.State, got.FailureReason)
	}
	if got.Attempts != 1 {
		t.Fatalf("attempts=%d", got.Attempts)
	}
}

func TestRateLimitStopsAccountAndAuthInvalidRequiresRebind(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{saveErr: ClassifyError(429, "访问频繁，已触发风控", nil)}
	svc := newTestService(st, cred, p, nil, nil, nil)

	t1, _, _ := svc.Submit(ctx, "https://115.com/s/rl", "/d", "")
	_, _ = svc.RunOnce(ctx)
	g1, _ := st.GetTransferTask(ctx, t1.ID)
	if g1.State != store.TransferRateLimited {
		t.Fatalf("429 应落 rate_limited, got %s", g1.State)
	}
	if status, _ := cred.Status(ctx, "p115"); status != "rate_limited" {
		t.Fatalf("凭据状态应标 rate_limited, got %s", status)
	}
	// 风控期间同账号新任务不应执行（不消耗 attempts）。
	t2, _, _ := svc.Submit(ctx, "https://115.com/s/rl2", "/d", "")
	_, _ = svc.RunOnce(ctx)
	g2, _ := st.GetTransferTask(ctx, t2.ID)
	if g2.State != store.TransferPending || g2.Attempts != 0 {
		t.Fatalf("风控期间应停在 pending/attempts=0, got %s/%d", g2.State, g2.Attempts)
	}
	// 人工恢复后可以继续跑。
	if err := svc.UnblockAccount(ctx, "p115"); err != nil {
		t.Fatal(err)
	}
	p.saveErr = ClassifyError(403, "未登录", nil)
	_, _ = svc.RunOnce(ctx)
	g2b, _ := st.GetTransferTask(ctx, t2.ID)
	if g2b.State != store.TransferAuthInvalid {
		t.Fatalf("403 应落 auth_invalid, got %s", g2b.State)
	}
	if status, _ := cred.Status(ctx, "p115"); status != "auth_invalid" {
		t.Fatalf("凭据状态应标 auth_invalid, got %s", status)
	}
}

func TestReadFailureBackoffThenRetry(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	// 只读阶段失败（列目录）仍按退避自动重试。
	p := &fakeP115{listErr: errors.New("boom")}
	svc := newTestService(st, cred, p, nil, nil, func(c *Config) {
		c.Backoff = []time.Duration{300 * time.Millisecond}
	})
	tk, _, _ := svc.Submit(ctx, "https://115.com/s/backoff", "/d", "")
	_, _ = svc.RunOnce(ctx)
	g1, _ := st.GetTransferTask(ctx, tk.ID)
	if g1.State != store.TransferFailed || g1.Attempts != 1 {
		t.Fatalf("首次失败: state=%s attempts=%d", g1.State, g1.Attempts)
	}
	// 退避窗口内不重试。
	if n, _ := svc.RunOnce(ctx); n != 0 {
		t.Fatalf("退避窗口内不应重试, processed=%d", n)
	}
	// 超过退避后重试一次（仍失败 → attempts=2）。
	time.Sleep(350 * time.Millisecond)
	_, _ = svc.RunOnce(ctx)
	g2, _ := st.GetTransferTask(ctx, tk.ID)
	if g2.Attempts != 2 {
		t.Fatalf("退避后应重试, attempts=%d", g2.Attempts)
	}
	// 手动重试清空计数。
	if err := svc.Retry(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	g3, _ := st.GetTransferTask(ctx, tk.ID)
	if g3.State != store.TransferPending || g3.Attempts != 0 || g3.FailureReason != "" {
		t.Fatalf("手动重试应复位: %+v", g3)
	}
}

// 写操作失败（结果未知）不自动重试，需人工核对远端后 Retry。
func TestWriteFailureRequiresManualRetry(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{saveErr: errors.New("boom")}
	svc := newTestService(st, cred, p, nil, nil, func(c *Config) {
		c.Backoff = []time.Duration{time.Millisecond}
	})
	tk, _, _ := svc.Submit(ctx, "https://115.com/s/wfail", "/d", "")
	_, _ = svc.RunOnce(ctx)
	g1, _ := st.GetTransferTask(ctx, tk.ID)
	if g1.State != store.TransferFailed || g1.Attempts != svc.cfg.MaxAttempts {
		t.Fatalf("写失败应标 failed 且不再自动重试: state=%s attempts=%d", g1.State, g1.Attempts)
	}
	if !strings.Contains(g1.FailureReason, "写操作结果未知") {
		t.Fatalf("失败原因应提示核对远端: %q", g1.FailureReason)
	}
	time.Sleep(5 * time.Millisecond)
	if n, _ := svc.RunOnce(ctx); n != 0 {
		t.Fatalf("写失败不应自动重试, processed=%d", n)
	}
	// 人工 Retry 后可再次执行。
	if err := svc.Retry(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	p.saveErr = nil
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	g2, _ := st.GetTransferTask(ctx, tk.ID)
	if g2.State != store.TransferDone {
		t.Fatalf("手动重试后应完成: %s (%s)", g2.State, g2.FailureReason)
	}
}

// 风控冷却持久化 + 阶梯升级（60s→5m→15m→30m），非重启清零。
func TestRateLimitCooldownPersistsAndEscalates(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{saveErr: ClassifyError(429, "频率过快", nil)}
	now := time.Now()
	svc := newTestService(st, cred, p, nil, nil, func(c *Config) { c.Now = func() time.Time { return now } })
	t1, _, _ := svc.Submit(ctx, "https://115.com/s/cd1", "/d", "")
	_, _ = svc.RunOnce(ctx)
	g1, _ := st.GetTransferTask(ctx, t1.ID)
	if g1.State != store.TransferRateLimited {
		t.Fatalf("应落 rate_limited: %s", g1.State)
	}
	lvl, until, err := st.GetAccountCooldown(ctx, "p115")
	if err != nil || lvl != 1 || until.Sub(now) < 59*time.Second {
		t.Fatalf("首档冷却应 ~60s: level=%d until=%v err=%v", lvl, until, err)
	}
	// 冷却未到期（模拟重启：新建 service，状态从库读）→ 仍阻塞，不消耗 attempts。
	svc2 := newTestService(st, cred, p, nil, nil, func(c *Config) { c.Now = func() time.Time { return now.Add(30 * time.Second) } })
	t2, _, _ := svc2.Submit(ctx, "https://115.com/s/cd2", "/d", "")
	if n, _ := svc2.RunOnce(ctx); n != 0 {
		t.Fatalf("冷却未到期应跳过, processed=%d", n)
	}
	g2, _ := st.GetTransferTask(ctx, t2.ID)
	if g2.Attempts != 0 {
		t.Fatalf("冷却期间不应消耗 attempts: %d", g2.Attempts)
	}
	// 冷却到期后自动恢复 ok，且再次风控升级到第二档（5m）。
	svc3 := newTestService(st, cred, p, nil, nil, func(c *Config) { c.Now = func() time.Time { return now.Add(61 * time.Second) } })
	if _, err := svc3.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	lvl2, until2, _ := st.GetAccountCooldown(ctx, "p115")
	if lvl2 != 2 || until2.Sub(now.Add(61*time.Second)) < 4*time.Minute {
		t.Fatalf("二次风控应升到 5m 档: level=%d until=%v", lvl2, until2)
	}
}

func TestCrossPanRetryAfterDownloadFailure(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{{Path: "电影/片.mkv", Size: 10}}}
	base := sliceDownloader([]byte("0123456789"))
	failOnce := true
	flakyDL := func(c context.Context, u string, h map[string]string, off, length int64) ([]byte, error) {
		if failOnce && off >= 4 {
			failOnce = false
			return nil, errors.New("download part failed")
		}
		return base(c, u, h, off, length)
	}
	svc := newTestService(st, cred, p, q, flakyDL, nil)
	tk, _, _ := svc.Submit(ctx, "https://pan.quark.cn/s/q1", "/待整理", "crosspan")
	_, _ = svc.RunOnce(ctx)
	subs, _ := st.ListTransferSubtasks(ctx, tk.ID)
	if len(subs) != 1 || subs[0].State != "failed" || subs[0].UploadedParts != 1 {
		t.Fatalf("第 2 片下载失败应保留进度 1/3: %+v", subs)
	}
	if len(q.deleted) != 0 {
		t.Fatalf("失败批次不应清理中转目录: %v", q.deleted)
	}
	if len(p.files) != 0 {
		t.Fatalf("下载失败不应上传任何内容: %v", p.files)
	}
	if q.saves != 1 {
		t.Fatalf("首次执行应转存夸克 1 次, 实际 %d", q.saves)
	}
	// 恢复后重试：整文件重传（115 极简路径不支持按片续传）。
	if err := svc.Retry(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = svc.RunOnce(ctx)
	subs2, _ := st.ListTransferSubtasks(ctx, tk.ID)
	if len(subs2) != 1 || subs2[0].State != "done" {
		t.Fatalf("重试后应 done: %+v", subs2)
	}
	if got := p.uploads; got != 1 {
		t.Fatalf("重试应整文件上传 1 次, 实际 %d", got)
	}
	if len(p.files["/待整理/电影/片.mkv"]) != 10 {
		t.Fatalf("目标文件内容不完整: %d", len(p.files["/待整理/电影/片.mkv"]))
	}
	if len(q.deleted) != 1 {
		t.Fatalf("批次完成应清理中转目录: %v", q.deleted)
	}
	if q.saves != 1 {
		t.Fatalf("重试应复用已有子任务，不重复转存夸克: %d", q.saves)
	}
}

// TestCrossPanUsesPerTaskTempSubdir 确认每个跨盘任务用独立中转子目录（task-<id>）：
// 转存、取链、清理都落在该子目录上，不碰中转根目录与其他任务的文件。
func TestCrossPanUsesPerTaskTempSubdir(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{{Path: "电影/片.mkv", Size: 10}}}
	svc := newTestService(st, cred, p, q, sliceDownloader([]byte("0123456789")), nil)
	tk, _, err := svc.Submit(ctx, "https://pan.quark.cn/s/q1", "/待整理", "crosspan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	wantRel := fmt.Sprintf("task-%d", tk.ID)
	wantDir := "/pandanexus-transfer/" + wantRel
	if len(q.saveDirs) != 1 || q.saveDirs[0] != wantDir {
		t.Fatalf("转存应落在任务子目录 %s, 实际 %v", wantDir, q.saveDirs)
	}
	if len(q.dlPaths) != 1 || q.dlPaths[0] != wantRel+"/电影/片.mkv" {
		t.Fatalf("取链路径应带任务子目录前缀, 实际 %v", q.dlPaths)
	}
	if len(q.deleted) != 1 || q.deleted[0] != wantDir {
		t.Fatalf("清理只应删任务子目录 %s, 实际 %v", wantDir, q.deleted)
	}
	for _, d := range q.deleted {
		if d == "/pandanexus-transfer" {
			t.Fatalf("不应删中转根目录: %v", q.deleted)
		}
	}
}

// TestCrossPanEmptyDirSubtask 确认空目录走独立目录子任务：建目录后 done，
// 不走下载/上传（BR-2 §4 目录型跨盘，否则转存后空目录会丢）。
func TestCrossPanEmptyDirSubtask(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{
		{Path: "特典/花絮", IsDir: true}, // 空目录
		{Path: "电影/片.mkv", Size: 10},
	}}
	svc := newTestService(st, cred, p, q, sliceDownloader([]byte("0123456789")), nil)
	if _, _, err := svc.Submit(ctx, "https://pan.quark.cn/s/q2", "/待整理", "crosspan"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.dirs) != 1 || p.dirs[0] != "/待整理/特典/花絮" {
		t.Fatalf("应给空目录建目录: %v", p.dirs)
	}
	subs, err := st.ListTransferSubtasks(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var dirSub *store.TransferSubtask
	for i := range subs {
		if strings.HasSuffix(subs[i].FilePath, "/") {
			dirSub = &subs[i]
		}
	}
	if dirSub == nil || dirSub.State != "done" || dirSub.Reason != "空目录" {
		t.Fatalf("空目录子任务应为 done/空目录: %+v", dirSub)
	}
	// 目录不参与下载取链与查重。
	if len(q.dlPaths) != 1 || strings.Contains(q.dlPaths[0], "花絮") {
		t.Fatalf("目录不应取链: %v", q.dlPaths)
	}
}

// TestCrossPanForwardsDownloadHeaders 确认夸克直链所需的 Cookie/UA 会透传给下载器
// （夸克 CDN 不带 Cookie 一律 412 Precondition Failed，实测 2026-12-28）。
func TestCrossPanForwardsDownloadHeaders(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{{Path: "a/b.txt", Size: 10}}, download: "https://dl-pc-sz.drive.quark.cn/x"}
	var gotHeader map[string]string
	dl := func(_ context.Context, _ string, headers map[string]string, off, length int64) ([]byte, error) {
		gotHeader = headers
		data := []byte("0123456789")
		if off >= int64(len(data)) {
			return nil, nil
		}
		end := off + length
		if length <= 0 || end > int64(len(data)) {
			end = int64(len(data))
		}
		return data[off:end], nil
	}
	svc := newTestService(st, cred, p, q, dl, nil)
	tk, _, _ := svc.Submit(ctx, "https://pan.quark.cn/s/q2", "/待整理", "crosspan")
	_, _ = svc.RunOnce(ctx)
	subs, _ := st.ListTransferSubtasks(ctx, tk.ID)
	if len(subs) != 1 || subs[0].State != "done" {
		t.Fatalf("应完成: %+v", subs)
	}
	if gotHeader["Cookie"] == "" || gotHeader["User-Agent"] == "" {
		t.Fatalf("下载器必须收到 Cookie 与 UA，实际: %v", gotHeader)
	}
}

// TestQuarkAdapterAbsPath 校验「相对中转目录路径 → 夸克绝对路径」的拼接。
func TestQuarkAdapterAbsPath(t *testing.T) {
	a := &QuarkAdapter{TempDir: "/pandanexus-transfer"}
	cases := map[string]string{
		"":           "/pandanexus-transfer",
		"a/b.txt":    "/pandanexus-transfer/a/b.txt",
		"/a/b.txt":   "/pandanexus-transfer/a/b.txt",
		"电影/片 1.mkv": "/pandanexus-transfer/电影/片 1.mkv",
	}
	for in, want := range cases {
		if got := a.abs(in); got != want {
			t.Errorf("abs(%q)=%q want %q", in, got, want)
		}
	}
}

// TestStaleTaskRecovery 确认超时无进度的「执行中」任务会被复位为 pending（进程被杀残留状态）。
func TestStaleTaskRecovery(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{{Path: "a.txt", Size: 5}}}
	base := sliceDownloader([]byte("hello"))
	// 用「未来 20 分钟」的时钟模拟任务已 20 分钟没有进度落库（updated_at 由 store 用真实时间写）。
	svc := newTestService(st, cred, p, q, base, func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	})
	tk, _, _ := svc.Submit(ctx, "https://pan.quark.cn/s/q1", "/待整理", "crosspan")
	tk.State = store.TransferTransferring
	if err := st.UpdateTransferTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetTransferTask(ctx, tk.ID)
	if got.State != store.TransferDone {
		t.Fatalf("超时残留任务应恢复并完成: %+v", got)
	}
}

func TestCrossPanBigFileStagedMultipart(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	data := []byte("0123456789abcdefghij") // 20 字节；把极简上限调到 8 字节 → 走暂存 + 4.0 分片路径
	q := &fakeQuark{files: []ShareFile{{Path: "dir/big.bin", Size: int64(len(data))}}}
	staging := t.TempDir()
	svc := newTestService(st, cred, p, q, sliceDownloader(data), func(c *Config) {
		c.SimpleUploadLimit = 8
		c.StagingDir = staging
	})
	tk, _, _ := svc.Submit(ctx, "https://pan.quark.cn/s/big", "/待整理", "crosspan")
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetTransferTask(ctx, tk.ID)
	if got.State != store.TransferDone {
		t.Fatalf("大文件跨盘应 done, got %s (%s)", got.State, got.FailureReason)
	}
	if string(p.files["/待整理/dir/big.bin"]) != string(data) {
		t.Fatalf("上传内容不一致: %q", p.files["/待整理/dir/big.bin"])
	}
	// 暂存文件应在上传后删除。
	left, _ := os.ReadDir(staging)
	if len(left) != 0 {
		t.Fatalf("暂存目录应清空: %v", left)
	}
}
