package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"pandanexus/internal/netdisk"
)

// P115Adapter 用「已绑定的 115 cookie（CredStore 加密保管）」实现 P115 契约（BR-2 §2）。
//
// 已实现（接口已在 xibei16g 实测可达）：
//   - List：按目录路径列目录（netdisk.ListDir 逐级解析路径）；
//   - VerifyUpload：校验目标文件存在且大小一致（用目录列表比对）。
//
// 待实测回填（M-2 / M-3）：SaveShare（分享转存）、UploadPart（分片上传）、Delete。
// 这些方法返回 FailNotImplemented，上层据此把任务标 failed 并写「适配器接口待实测」，
// 不会静默成功、也不会触发风控（不重试）。
type P115Adapter struct {
	cli  *netdisk.P115
	cred *CredStore
}

// NewP115Adapter 构造 115 适配器。
func NewP115Adapter(cli *netdisk.P115, cred *CredStore) *P115Adapter {
	return &P115Adapter{cli: cli, cred: cred}
}

func (a *P115Adapter) cookie(ctx context.Context) (string, error) {
	if a.cred == nil {
		return "", &Failure{Kind: FailAuthInvalid, Err: errors.New("115 凭据存储未初始化")}
	}
	c, err := a.cred.GetCookie(ctx, "p115")
	if err != nil {
		return "", &Failure{Kind: FailAuthInvalid, Err: fmt.Errorf("115 未绑定: %w", err)}
	}
	if strings.TrimSpace(c) == "" {
		return "", &Failure{Kind: FailAuthInvalid, Err: errors.New("115 未绑定")}
	}
	return c, nil
}

// resolveCID 逐级解析 115 目录路径为 cid（根为 0）。
func (a *P115Adapter) resolveCID(ctx context.Context, cookie, dir string) (string, error) {
	clean := strings.Trim(path.Clean("/"+strings.TrimSpace(dir)), "/")
	if clean == "" || clean == "." {
		return "0", nil
	}
	cid := "0"
	for _, name := range strings.Split(clean, "/") {
		entries, err := a.cli.ListDir(ctx, cookie, cid)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.Name == name && e.IsDir {
				found = e.ID
				break
			}
		}
		if found == "" {
			return "", &Failure{Kind: FailNotFound, Err: fmt.Errorf("115 目录不存在: %s", dir)}
		}
		cid = found
	}
	return cid, nil
}

// List 列出目录条目（BR-2 §3 / §4 / §5 查重与 verify）。
func (a *P115Adapter) List(ctx context.Context, dir string) ([]ShareFile, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := a.resolveCID(ctx, cookie, dir)
	if err != nil {
		return nil, err
	}
	entries, err := a.cli.ListDir(ctx, cookie, cid)
	if err != nil {
		return nil, err
	}
	out := make([]ShareFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		out = append(out, ShareFile{Path: e.Name, Size: e.Size})
	}
	return out, nil
}

// p115Err 把 netdisk 的错误归一为 Failure（含归属账号 + 鉴权/风控分类）。
func p115Err(err error) error {
	if err == nil {
		return nil
	}
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	nf := ClassifyError(0, "", err)
	out := *nf
	out.Account = "p115"
	return &out
}

// maxShareDepth 限制分享目录递归深度，避免异常目录树（环/超深）把任务拖死。
const maxShareDepth = 16

// ShareFiles 取分享详情清单（M-2）：递归展开目录，Path 为相对路径（保结构）。
func (a *P115Adapter) ShareFiles(ctx context.Context, shareURL string) ([]ShareFile, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return nil, err
	}
	link, err := netdisk.ParseP115Share(shareURL)
	if err != nil {
		return nil, &Failure{Kind: FailNotFound, Account: "p115", Err: err}
	}
	root, err := a.cli.ShareListAll(ctx, cookie, link, "0")
	if err != nil {
		return nil, p115Err(err)
	}
	var out []ShareFile
	seen := map[string]bool{}
	var walk func(cid, prefix string, depth int) error
	walk = func(cid, prefix string, depth int) error {
		if depth > maxShareDepth || seen[cid] {
			return nil
		}
		seen[cid] = true
		entries, err := a.cli.ShareListAll(ctx, cookie, link, cid)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := strings.TrimSpace(e.Name)
			if name == "" {
				continue
			}
			rel := name
			if prefix != "" {
				rel = path.Join(prefix, name)
			}
			if e.IsDir {
				if err := walk(e.ID, rel, depth+1); err != nil {
					return err
				}
				continue
			}
			out = append(out, ShareFile{Path: rel, Size: e.Size})
		}
		return nil
	}
	for _, e := range root {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		if e.IsDir {
			if err := walk(e.ID, name, 1); err != nil {
				return nil, p115Err(err)
			}
			continue
		}
		out = append(out, ShareFile{Path: name, Size: e.Size})
	}
	return out, nil
}

// SaveShare 把分享内容整体转存到 targetDir（M-2 写操作）。
// 115 的转存接口只接受「分享内单个 id」：这里对分享根层每一项逐个调 share/receive
// （目录项传自身 cid，115 会连目录结构一起转存）。
func (a *P115Adapter) SaveShare(ctx context.Context, shareURL, targetDir string) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	link, err := netdisk.ParseP115Share(shareURL)
	if err != nil {
		return &Failure{Kind: FailNotFound, Account: "p115", Err: err}
	}
	targetCID, err := a.resolveCID(ctx, cookie, targetDir)
	if err != nil {
		return p115Err(err)
	}
	root, err := a.cli.ShareListAll(ctx, cookie, link, "0")
	if err != nil {
		return p115Err(err)
	}
	if len(root) == 0 {
		return &Failure{Kind: FailNotFound, Account: "p115", Err: errors.New("115 分享为空")}
	}
	for _, e := range root {
		if strings.TrimSpace(e.ID) == "" {
			continue
		}
		if err := a.cli.ShareReceive(ctx, cookie, link, e.ID, targetCID); err != nil {
			return p115Err(err)
		}
	}
	return nil
}

// maxSimpleUploadSize 是 115 极简上传路径（sampleinitupload）的硬上限：5 GiB。
const maxSimpleUploadSize = int64(5) << 30

// UploadFile 上传完整文件到 targetPath（M-2 实测路径：sampleinitupload + OSS 单请求，≤5GiB）。
func (a *P115Adapter) UploadFile(ctx context.Context, targetPath string, size int64, r io.Reader) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	clean := strings.Trim(path.Clean("/"+strings.TrimSpace(targetPath)), "/")
	if clean == "" || clean == "." {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: errors.New("netdisk: 上传路径非法")}
	}
	if size <= 0 {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: errors.New("netdisk: 上传大小未知")}
	}
	if size > maxSimpleUploadSize {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: fmt.Errorf("netdisk: 文件 %d 字节超过 115 单请求上传上限 5GiB", size)}
	}
	dir, base := path.Dir("/"+clean), path.Base(clean)
	// 目标目录不存在时自动创建（幂等；建目录写在 doWrite 限速内）。
	cid, err := a.cli.EnsureDir(ctx, cookie, dir)
	if err != nil {
		return p115Err(err)
	}
	if _, err := a.cli.UploadFile(ctx, cookie, cid, base, r, size); err != nil {
		return p115Err(err)
	}
	return nil
}

// UploadFileMultipart 用 115 正式上传协议（4.0 秒传预检 + OSS 分片）上传本地暂存文件，
// 用于超过极简路径 5GiB 上限的大文件（需要随机读 + 整文件 SHA-1 + 串行分片）。
func (a *P115Adapter) UploadFileMultipart(ctx context.Context, targetPath, localPath string, size int64) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	clean := strings.Trim(path.Clean("/"+strings.TrimSpace(targetPath)), "/")
	if clean == "" || clean == "." {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: errors.New("netdisk: 上传路径非法")}
	}
	src, err := netdisk.OpenFileSource(localPath)
	if err != nil {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: fmt.Errorf("打开暂存文件失败: %w", err)}
	}
	defer src.Close()
	if src.Size() <= 0 {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: errors.New("netdisk: 暂存文件为空")}
	}
	if size > 0 && src.Size() != size {
		return &Failure{Kind: FailUnknown, Account: "p115", Err: fmt.Errorf("暂存文件大小 %d 与期望 %d 不一致", src.Size(), size)}
	}
	dir, base := path.Dir("/"+clean), path.Base(clean)
	cid, err := a.cli.EnsureDir(ctx, cookie, dir)
	if err != nil {
		return p115Err(err)
	}
	if _, err := a.cli.UploadFileMultipart(ctx, cookie, cid, base, src, netdisk.UploadMultipartOptions{}); err != nil {
		return p115Err(err)
	}
	return nil
}

// VerifyUpload 校验目标文件存在且大小一致（BR-2 §4 校验闭环）。
func (a *P115Adapter) VerifyUpload(ctx context.Context, targetPath string, size int64) (bool, error) {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return false, err
	}
	dir := path.Dir(strings.TrimRight(targetPath, "/"))
	base := path.Base(strings.TrimRight(targetPath, "/"))
	cid, err := a.resolveCID(ctx, cookie, dir)
	if err != nil {
		return false, err
	}
	entries, err := a.cli.ListDir(ctx, cookie, cid)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Name == base && !e.IsDir {
			if size <= 0 {
				return true, nil
			}
			return e.Size == size, nil
		}
	}
	return false, nil
}

// Mkdir 建 115 目录（含父目录，幂等）；目录型跨盘的空目录用（BR-2 §4，写在 doWrite 限速内）。
func (a *P115Adapter) Mkdir(ctx context.Context, dir string) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	if _, err := a.cli.EnsureDir(ctx, cookie, dir); err != nil {
		return p115Err(err)
	}
	return nil
}

// Delete 把 115 里的路径（文件或目录）移入回收站（M-2 写操作）；不存在视为成功（幂等）。
func (a *P115Adapter) Delete(ctx context.Context, p string) error {
	cookie, err := a.cookie(ctx)
	if err != nil {
		return err
	}
	clean := strings.Trim(path.Clean("/"+strings.TrimSpace(p)), "/")
	if clean == "" || clean == "." {
		return errors.New("netdisk: 拒绝删除 115 根目录")
	}
	dir, base := path.Dir("/"+clean), path.Base(clean)
	parentCID, err := a.resolveCID(ctx, cookie, dir)
	if err != nil {
		if f := ClassifyError(0, "", err); f.Kind == FailNotFound {
			return nil
		}
		return p115Err(err)
	}
	entries, err := a.cli.ListDir(ctx, cookie, parentCID)
	if err != nil {
		return p115Err(err)
	}
	var ids []string
	for _, e := range entries {
		if e.Name == base {
			ids = append(ids, e.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := a.cli.DeleteFiles(ctx, cookie, parentCID, ids); err != nil {
		return p115Err(err)
	}
	return nil
}
