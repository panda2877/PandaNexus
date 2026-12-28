package transfer

import (
	"context"
	"errors"
	"fmt"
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

// ShareFiles 取分享详情清单（M-2 待实测：115 分享接口尚未接入）。
func (a *P115Adapter) ShareFiles(ctx context.Context, shareURL string) ([]ShareFile, error) {
	return nil, NotImplemented("115 分享详情接口（ShareFiles）")
}

// SaveShare 转存分享到目标目录（M-2 待实测）。
func (a *P115Adapter) SaveShare(ctx context.Context, shareURL, targetDir string) error {
	return NotImplemented("115 分享转存接口（SaveShare）")
}

// UploadPart 分片上传（M-3 待实测）。
func (a *P115Adapter) UploadPart(ctx context.Context, targetPath string, part, totalParts int, data []byte) error {
	return NotImplemented("115 分片上传接口（UploadPart）")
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

// Delete 删除目标文件（M-3 待实测）。
func (a *P115Adapter) Delete(ctx context.Context, p string) error {
	return NotImplemented("115 删除接口（Delete）")
}
