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
	FailAuthInvalid = "auth_invalid"  // 未登录/验证码 → 需人工重新授权，不自动重试
	FailRateLimit   = "rate_limited"  // 风控 → 立即停该账号任务，不重试
	FailNotFound    = "not_found"     // 资源不存在/已删除
	FailConflict    = "conflict"      // 目标已存在
	FailUnknown     = "unknown"
)

// Failure 是适配器返回的错误分类结果（原始状态码/文本落库存档，便于归因）。
type Failure struct {
	Kind   string
	Status int
	Body   string
	Err    error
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

// ShareFile 是分享链接内的一个文件。
type ShareFile struct {
	Path string // 相对路径
	Size int64
}

// P115 是 115 客户端适配器契约（BR-2 §2）。端点与鉴权形态待 M-2 实测回填。
type P115 interface {
	List(ctx context.Context, dir string) ([]string, error)
	SaveShare(ctx context.Context, shareURL, targetDir string) error
	UploadPart(ctx context.Context, targetPath string, part, totalParts int, data []byte) error
	VerifyUpload(ctx context.Context, targetPath string, size int64) (bool, error)
	Delete(ctx context.Context, path string) error
	PlayURL(ctx context.Context, fileID string) (string, time.Time, error)
	Quota(ctx context.Context) (total, used int64, err error)
}

// Quark 是夸克客户端适配器契约（BR-2 §2，夸克只做中转）。
type Quark interface {
	SaveShare(ctx context.Context, shareURL, dir string) ([]ShareFile, error)
	DownloadURL(ctx context.Context, path string) (string, error)
	Delete(ctx context.Context, path string) error
	Quota(ctx context.Context) (total, used int64, err error)
}

// Downloader 把直链内容按字节范围拉取（测试与 e2e 可注入）。
type Downloader func(ctx context.Context, url string) ([]byte, error)
