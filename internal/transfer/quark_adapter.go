package transfer

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"pandanexus/internal/netdisk"
)

// QuarkAdapter 是夸克适配器的真实实现（M-3 实测回填，2026-12-28）。
//
// 夸克在系统里只承担「收藏 / 中转」：分享转存到 cfg.QuarkTempDir → Downloader 分片下载
// → 上传 115 → 批次结束清理。实测结论：
//   - 分享：token → detail（递归翻目录）→ save（异步 task，等待 status=2）
//   - 取链：/file/download（必须带 PC 客户端 UA，否则 23018）
//   - 下载：CDN 直链**必须带 Cookie**（否则 412 Precondition Failed），且支持 Range
//   - 删除：/file/delete action_type=2 + filelist（异步 task）
type QuarkAdapter struct {
	Cred    *CredStore
	Client  *netdisk.Quark
	TempDir string
	Timeout time.Duration
}

// NewQuarkAdapter 构造夸克适配器（cookie 由 CredStore 加密保管）。
func NewQuarkAdapter(cred *CredStore, tempDir string) *QuarkAdapter {
	return &QuarkAdapter{Cred: cred, Client: netdisk.NewQuark(), TempDir: tempDir, Timeout: 90 * time.Second}
}

func (a *QuarkAdapter) client() *netdisk.Quark {
	if a.Client != nil {
		return a.Client
	}
	return netdisk.NewQuark()
}

func (a *QuarkAdapter) cookie(ctx context.Context) (string, error) {
	if a.Cred == nil {
		return "", &Failure{Kind: FailAuthInvalid, Account: "quark", Err: errors.New("夸克凭据未配置")}
	}
	c, err := a.Cred.GetCookie(ctx, "quark")
	if err != nil {
		return "", &Failure{Kind: FailAuthInvalid, Account: "quark", Err: fmt.Errorf("读取夸克 Cookie 失败: %w", err)}
	}
	if strings.TrimSpace(c) == "" {
		return "", &Failure{Kind: FailAuthInvalid, Account: "quark", Err: errors.New("夸克未绑定（Cookie 为空）")}
	}
	return c, nil
}

// quarkErr 把 netdisk 的错误归一为 Failure（含归属账号 + 鉴权失效识别）。
func quarkErr(err error) error {
	if err == nil {
		return nil
	}
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	nf := ClassifyError(0, "", err)
	out := *nf
	out.Account = "quark"
	var ae *netdisk.ErrQuarkAPI
	if errors.As(err, &ae) {
		out.Status = ae.Status
		out.Body = ae.Message
		if ae.Code == 31001 || ae.Code == 14001 {
			out.Kind = FailAuthInvalid
		}
	}
	return &out
}

// SaveShare 把夸克分享内容转存到 dir（通常是 QuarkTempDir），并返回【展开后】的文件清单。
//
// 目录分享会递归展开，返回的 Path 是相对 dir 的路径（保结构），与转存后的实际目录一致。
func (a *QuarkAdapter) SaveShare(ctx context.Context, shareURL, dir string) ([]ShareFile, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return nil, err
	}
	pwdID, pwd, err := netdisk.QuarkShareID(shareURL)
	if err != nil {
		return nil, &Failure{Kind: FailNotFound, Account: "quark", Err: err}
	}
	q := a.client()
	stoken, err := q.ShareToken(ctx, cookie, pwdID, pwd)
	if err != nil {
		return nil, quarkErr(err)
	}
	// 1. 递归展开清单（保相对路径）。
	var files []ShareFile
	if err := walkShare(ctx, q, cookie, pwdID, stoken, "0", "", &files); err != nil {
		return nil, quarkErr(err)
	}
	// 2. 目标目录就绪。
	toFID, err := q.EnsureDir(ctx, cookie, dir)
	if err != nil {
		return nil, quarkErr(err)
	}
	// 3. 转存分享根层项（目录整体转存即保留结构）。
	root, err := q.ShareDetail(ctx, cookie, pwdID, stoken, "0")
	if err != nil {
		return nil, quarkErr(err)
	}
	if len(root) == 0 {
		return nil, &Failure{Kind: FailNotFound, Account: "quark", Err: errors.New("夸克分享为空")}
	}
	fids := make([]string, 0, len(root))
	tokens := make([]string, 0, len(root))
	for _, f := range root {
		fids = append(fids, f.FID)
		tokens = append(tokens, f.Token)
	}
	taskID, err := q.SaveShare(ctx, cookie, pwdID, stoken, toFID, fids, tokens)
	if err != nil {
		return nil, quarkErr(err)
	}
	if taskID != "" {
		if _, err := q.WaitTask(ctx, cookie, taskID, a.timeout()); err != nil {
			return nil, quarkErr(err)
		}
	}
	return files, nil
}

func (a *QuarkAdapter) timeout() time.Duration {
	if a.Timeout <= 0 {
		return 90 * time.Second
	}
	return a.Timeout
}

// walkShare 递归列分享目录，产出相对路径清单。非空目录由文件路径隐含（上传时
// EnsureDir 自动建）；空目录发独立 IsDir 项，否则转存后会丢（BR-2 §4 目录型跨盘）。
func walkShare(ctx context.Context, q *netdisk.Quark, cookie, pwdID, stoken, pdirFID, prefix string, out *[]ShareFile) error {
	items, err := q.ShareDetail(ctx, cookie, pwdID, stoken, pdirFID)
	if err != nil {
		return err
	}
	if len(items) == 0 && prefix != "" {
		// 本身是个空目录：记一笔，让 115 侧也建出这个目录。
		*out = append(*out, ShareFile{Path: prefix, IsDir: true})
		return nil
	}
	for _, it := range items {
		name := strings.TrimSpace(it.Name)
		if name == "" {
			continue
		}
		rel := name
		if prefix != "" {
			rel = path.Join(prefix, name)
		}
		if it.IsDir {
			if err := walkShare(ctx, q, cookie, pwdID, stoken, it.FID, rel, out); err != nil {
				return err
			}
			continue
		}
		*out = append(*out, ShareFile{Path: rel, Size: it.Size})
	}
	return nil
}

// abs 把「相对中转目录的路径」拼成夸克里的绝对路径。
func (a *QuarkAdapter) abs(rel string) string {
	base := strings.TrimRight(a.TempDir, "/")
	if base == "" {
		base = "/pandanexus-transfer"
	}
	rel = strings.TrimLeft(strings.TrimSpace(rel), "/")
	if rel == "" {
		return base
	}
	// 已经带 base 前缀的绝对路径（如清理中转目录时传 /pandanexus-transfer）不重复拼接。
	full := "/" + rel
	if full == base || strings.HasPrefix(full, base+"/") {
		return full
	}
	return path.Join(base, rel)
}

// DownloadURL 返回直链与其下载所需请求头（夸大 CDN 要求携带 Cookie + PC 客户端 UA，
// 否则 412 / 23018）。
func (a *QuarkAdapter) DownloadURL(ctx context.Context, relPath string) (DownloadLink, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return DownloadLink{}, err
	}
	q := a.client()
	fid, isDir, err := q.FindPath(ctx, cookie, a.abs(relPath))
	if err != nil {
		return DownloadLink{}, quarkErr(err)
	}
	if fid == "" {
		return DownloadLink{}, &Failure{Kind: FailNotFound, Account: "quark", Err: fmt.Errorf("夸克内找不到文件: %s", relPath)}
	}
	if isDir {
		return DownloadLink{}, &Failure{Kind: FailUnknown, Account: "quark", Err: fmt.Errorf("%s 是目录，不能取直链", relPath)}
	}
	info, err := q.DownloadURL(ctx, cookie, fid)
	if err != nil {
		return DownloadLink{}, quarkErr(err)
	}
	return DownloadLink{
		URL: info.DownloadURL,
		Headers: map[string]string{
			"Cookie":     cookie,
			"User-Agent": q.UA,
			"Referer":    "https://pan.quark.cn/",
		},
	}, nil
}

// Delete 删除夸克里的路径（文件或目录，异步任务）；路径不存在视为成功（幂等）。
func (a *QuarkAdapter) Delete(ctx context.Context, relPath string) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	q := a.client()
	fid, _, err := q.FindPath(ctx, cookie, a.abs(relPath))
	if err != nil {
		return quarkErr(err)
	}
	if fid == "" || fid == "0" {
		return nil
	}
	taskID, err := q.DeleteFiles(ctx, cookie, []string{fid})
	if err != nil {
		return quarkErr(err)
	}
	if taskID != "" {
		if _, err := q.WaitTask(ctx, cookie, taskID, a.timeout()); err != nil {
			return quarkErr(err)
		}
	}
	return nil
}

// 编译期确认满足契约。
var _ Quark = (*QuarkAdapter)(nil)
