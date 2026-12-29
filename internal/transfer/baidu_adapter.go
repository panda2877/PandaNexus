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

// BaiduAdapter 是百度网盘适配器的真实实现（2026-12-29，接口形态按百度网页版公开口径）。
//
// 百度在系统里与夸克同定位：只做「分享中转」。分享 → 校验提取码 → 转存到自己账号的
// 中转目录 → 下载直链 → 上传 115 → 批次结束清理。已知边界（真实接口需百度 Cookie 实测回填）：
//   - 转存：POST /share/transfer（同步，errno=0 即完成；无夸克式异步 task）
//   - 取直链：POST /api/download（fidlist）→ dlink；**下载 dlink 必须带 Cookie + 浏览器 UA + Referer**
//   - 风控：errno -70（操作频繁）/ -62（需滑块）→ rate_limited；errno -6 / 111 → auth_invalid
type BaiduAdapter struct {
	Cred    *CredStore
	Client  *netdisk.Baidu
	TempDir string
	Timeout time.Duration
}

// NewBaiduAdapter 构造百度适配器（cookie 由 CredStore 加密保管）。
func NewBaiduAdapter(cred *CredStore, tempDir string) *BaiduAdapter {
	return &BaiduAdapter{Cred: cred, Client: netdisk.NewBaidu(), TempDir: tempDir, Timeout: 90 * time.Second}
}

func (a *BaiduAdapter) client() *netdisk.Baidu {
	if a.Client != nil {
		return a.Client
	}
	return netdisk.NewBaidu()
}

func (a *BaiduAdapter) cookie(ctx context.Context) (string, error) {
	if a.Cred == nil {
		return "", &Failure{Kind: FailAuthInvalid, Account: "baidu", Err: errors.New("百度凭据未配置")}
	}
	c, err := a.Cred.GetCookie(ctx, "baidu")
	if err != nil {
		return "", &Failure{Kind: FailAuthInvalid, Account: "baidu", Err: fmt.Errorf("读取百度 Cookie 失败: %w", err)}
	}
	if strings.TrimSpace(c) == "" {
		return "", &Failure{Kind: FailAuthInvalid, Account: "baidu", Err: errors.New("百度未绑定（Cookie 为空）")}
	}
	return c, nil
}

// baiduErr 把 netdisk 的错误归一为 Failure（含归属账号 + 鉴权失效/风控识别）。
func baiduErr(err error) error {
	if err == nil {
		return nil
	}
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	nf := ClassifyError(0, "", err)
	out := *nf
	out.Account = "baidu"
	var ae *netdisk.ErrBaiduAPI
	if errors.As(err, &ae) {
		out.Status = ae.Status
		out.Body = ae.Message
		switch ae.Errno {
		case -6, 111:
			out.Kind = FailAuthInvalid
		case -70, -62:
			out.Kind = FailRateLimit
		case 12:
			out.Kind = FailConflict
		case 105, -9:
			out.Kind = FailNotFound
		}
	}
	return &out
}

// SaveShare 把百度分享内容转存到 dir（通常是百度中转目录），并返回【展开后】的文件清单。
//
// 目录分享转存根层项即保结构（与夸克一致）；返回的 Path 是相对 dir 的路径。
func (a *BaiduAdapter) SaveShare(ctx context.Context, shareURL, dir string) ([]ShareFile, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return nil, err
	}
	surl, pwd, err := netdisk.BaiduShareID(shareURL)
	if err != nil {
		return nil, &Failure{Kind: FailNotFound, Account: "baidu", Err: err}
	}
	b := a.client()
	var randsk string
	if pwd != "" {
		if randsk, err = b.ShareVerify(ctx, cookie, surl, pwd); err != nil {
			return nil, baiduErr(err)
		}
	}
	fullCookie := baiduCookieOf(cookie, randsk)
	// 1. 递归展开清单（保相对路径）。
	var files []ShareFile
	if err := walkBaiduShare(ctx, b, fullCookie, surl, "", "", &files); err != nil {
		return nil, baiduErr(err)
	}
	// 2. 目标目录就绪。
	if err := b.EnsureDir(ctx, cookie, dir); err != nil {
		return nil, baiduErr(err)
	}
	// 3. 转存分享根层项（目录整体转存即保留结构；转存为同步接口）。
	root, meta, err := b.ShareList(ctx, fullCookie, surl, "", "", true)
	if err != nil {
		return nil, baiduErr(err)
	}
	if len(root) == 0 {
		return nil, &Failure{Kind: FailNotFound, Account: "baidu", Err: errors.New("百度分享为空")}
	}
	fsids := make([]int64, 0, len(root))
	for _, f := range root {
		fsids = append(fsids, f.FSID)
	}
	if err := b.TransferShare(ctx, cookie, randsk, meta.ShareID, meta.UK, dir, fsids); err != nil {
		return nil, baiduErr(err)
	}
	return files, nil
}

func (a *BaiduAdapter) timeout() time.Duration {
	if a.Timeout <= 0 {
		return 90 * time.Second
	}
	return a.Timeout
}

// walkBaiduShare 递归列分享目录，产出相对路径清单（randsk 通过 cookie 里的 BDCLND 生效）。
func walkBaiduShare(ctx context.Context, b *netdisk.Baidu, cookie, surl, dir, prefix string, out *[]ShareFile) error {
	items, _, err := b.ShareList(ctx, cookie, surl, "", dir, dir == "")
	if err != nil {
		return err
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
			if err := walkBaiduShare(ctx, b, cookie, surl, it.Path, rel, out); err != nil {
				return err
			}
			continue
		}
		*out = append(*out, ShareFile{Path: rel, Size: it.Size})
	}
	return nil
}

// baiduCookieOf 合并用户 Cookie 与 BDCLND sekey（与 netdisk 包内逻辑一致的对齐点）。
func baiduCookieOf(cookie, randsk string) string {
	if randsk == "" {
		return cookie
	}
	if strings.Contains(cookie, "BDCLND=") {
		return cookie
	}
	if cookie == "" {
		return "BDCLND=" + randsk
	}
	return cookie + "; BDCLND=" + randsk
}

// abs 把「相对中转目录的路径」拼成百度里的绝对路径。
func (a *BaiduAdapter) abs(rel string) string {
	base := strings.TrimRight(a.TempDir, "/")
	if base == "" {
		base = "/pandanexus-baidu-transfer"
	}
	rel = strings.TrimLeft(strings.TrimSpace(rel), "/")
	if rel == "" {
		return base
	}
	full := "/" + rel
	if full == base || strings.HasPrefix(full, base+"/") {
		return full
	}
	return path.Join(base, rel)
}

// DownloadURL 返回直链与其下载所需请求头（百度 dlink 必须携带 Cookie + 浏览器 UA + Referer）。
func (a *BaiduAdapter) DownloadURL(ctx context.Context, relPath string) (DownloadLink, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return DownloadLink{}, err
	}
	b := a.client()
	entry, err := b.FindPath(ctx, cookie, a.abs(relPath))
	if err != nil {
		return DownloadLink{}, baiduErr(err)
	}
	if entry == nil || entry.IsDir {
		return DownloadLink{}, &Failure{Kind: FailNotFound, Account: "baidu", Err: fmt.Errorf("百度内找不到文件: %s", relPath)}
	}
	info, err := b.DownloadURL(ctx, cookie, entry.FSID)
	if err != nil {
		return DownloadLink{}, baiduErr(err)
	}
	return DownloadLink{
		URL: info.DownloadURL,
		Headers: map[string]string{
			"Cookie":     cookie,
			"User-Agent": b.UA,
			"Referer":    "https://pan.baidu.com/",
		},
	}, nil
}

// Delete 删除百度里的路径（文件或目录）；路径不存在视为成功（幂等）。
func (a *BaiduAdapter) Delete(ctx context.Context, relPath string) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	b := a.client()
	entry, err := b.FindPath(ctx, cookie, a.abs(relPath))
	if err != nil {
		var ae *netdisk.ErrBaiduAPI
		if errors.As(err, &ae) && ae.Errno == 404 {
			return nil // 路径不存在视为已删除
		}
		return baiduErr(err)
	}
	if entry == nil || entry.Path == "/" {
		return nil
	}
	if err := b.DeleteFiles(ctx, cookie, []string{entry.Path}); err != nil {
		var ae *netdisk.ErrBaiduAPI
		if errors.As(err, &ae) && ae.Errno == 404 {
			return nil
		}
		return baiduErr(err)
	}
	return nil
}

// 编译期确认满足契约（与夸克适配器同接口）。
var _ Baidu = (*BaiduAdapter)(nil)
