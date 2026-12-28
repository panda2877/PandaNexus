// Package transfer 实现 BR-2 网盘资源转存与跨盘复制：
// 凭据加密保管、接口适配器契约、幂等、全局单写 worker、限速与风控、任务状态机。
package transfer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 失败类别（BR-2 §1 / §6）。
const (
	FailAuthInvalid    = "auth_invalid"    // 未登录/验证码 → 需人工重新授权，不自动重试
	FailRateLimit      = "rate_limited"    // 风控 → 立即停该账号任务，不重试
	FailNotFound       = "not_found"       // 资源不存在/已删除
	FailConflict       = "conflict"        // 目标已存在
	FailNotImplemented = "not_implemented" // 适配器接口待实测（M-2 / M-3）
	FailUnknown        = "unknown"
)

// Failure 是适配器返回的错误分类结果（原始状态码/文本落库存档，便于归因）。
type Failure struct {
	Kind    string
	Account string // 失败归属账号（p115 / quark）；空则按任务类型取默认
	Status  int
	Body    string
	Err     error
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return fmt.Sprintf("%s: %v", f.Kind, f.Err)
	}
	return fmt.Sprintf("%s (HTTP %d)", f.Kind, f.Status)
}

// Unwrap 支持 errors.Is/As。
func (f *Failure) Unwrap() error { return f.Err }

// ClassifyError 把适配器返回的原始错误归一为 Failure（BR-2 §6：风控响应可识别）。
func ClassifyError(status int, body string, err error) *Failure {
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	low := strings.ToLower(body)
	kind := FailUnknown
	switch {
	case status == 401 || status == 403 ||
		strings.Contains(low, "未登录") || strings.Contains(low, "请登录") ||
		strings.Contains(low, "验证码") || strings.Contains(low, "captcha") ||
		strings.Contains(low, "login"):
		kind = FailAuthInvalid
	case status == 429 || strings.Contains(low, "风控") || strings.Contains(low, "频繁") ||
		strings.Contains(low, "too many") || strings.Contains(low, "rate limit") ||
		strings.Contains(low, "访问受限"):
		kind = FailRateLimit
	case status == 404 || status == 410:
		kind = FailNotFound
	case status == 409:
		kind = FailConflict
	}
	return &Failure{Kind: kind, Status: status, Body: body, Err: err}
}

// WithAccount 给失败标注归属账号（跨盘复制里区分夸克侧 / 115 侧），
// 使风控/鉴权失效能精确停对应账号的任务（BR-2 §6）。
func WithAccount(err error, account string) error {
	if err == nil {
		return nil
	}
	f := ClassifyError(0, "", err)
	nf := *f
	if nf.Account == "" {
		nf.Account = account
	}
	return &nf
}

// NotImplemented 构造「适配器接口待实测」错误（M-2 / M-3）。
func NotImplemented(what string) *Failure {
	return &Failure{Kind: FailNotImplemented, Err: fmt.Errorf("%s 未实现（待实测回填）", what)}
}

// ShareFile 是分享链接内的一个文件 / 目录列表中的一项。
type ShareFile struct {
	Path string // 相对路径（目录列表里是名称）
	Size int64
}

// P115 是 115 客户端适配器契约（BR-2 §2 / §3 / §4）。
type P115 interface {
	// List 按目录路径列出条目（BR-2 §3 查重、§4 跨盘查重、verify 校验）。
	List(ctx context.Context, dir string) ([]ShareFile, error)
	// ShareFiles 取分享详情（文件清单，BR-2 §3）；未实测时返回 FailNotImplemented（降级跳过查重）。
	ShareFiles(ctx context.Context, shareURL string) ([]ShareFile, error)
	SaveShare(ctx context.Context, shareURL, targetDir string) error
	UploadPart(ctx context.Context, targetPath string, part, totalParts int, data []byte) error
	VerifyUpload(ctx context.Context, targetPath string, size int64) (bool, error)
	Delete(ctx context.Context, path string) error
}

// DownloadLink 是下载直链及其所需请求头（夸克 CDN 强制 Cookie + PC 客户端 UA，否则 412）。
type DownloadLink struct {
	URL     string
	Headers map[string]string
}

// Quark 是夸克客户端适配器契约（BR-2 §2，夸克只做中转）。
// DownloadURL 的 path 是「相对中转目录」的路径（与 SaveShare 返回的 ShareFile.Path 一致）。
type Quark interface {
	SaveShare(ctx context.Context, shareURL, dir string) ([]ShareFile, error)
	DownloadURL(ctx context.Context, path string) (DownloadLink, error)
	Delete(ctx context.Context, path string) error
}

// Downloader 按字节范围拉取直链内容（BR-2 §4：分片下载 → 分片上传，不整文件入内存）。
//
// off 为起始偏移，length 为本次最多取多少字节（<=0 表示取到文件尾）。
// 返回实际取到的字节；短于 length 表示已到文件尾。
type Downloader func(ctx context.Context, rawURL string, headers map[string]string, off, length int64) ([]byte, error)

// Quota 是容量查询的可选能力（BR-9）；适配器未实现时返回 FailNotImplemented。
type Quota interface {
	Quota(ctx context.Context) (total, used int64, err error)
}

// PlayURL 是取播放直链的可选能力（BR-5 已由 linkprovider 承担，仅保留给容量/巡检复用）。
type PlayURL interface {
	PlayURL(ctx context.Context, fileID string) (string, time.Time, error)
}
