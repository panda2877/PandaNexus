// Package transfer 实现 BR-2 网盘资源转存与跨盘复制：
// 凭据加密保管、接口适配器契约、幂等、全局单写 worker、限速与风控、任务状态机。
package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// RateLimitCooldown 是风控冷却阶梯（115 社区实测保守值）：60s → 5min → 15min → 30min。
// 重复触发升级到下一档，正常成功清除档位；数值为缓存值，不是 115 官方阈值。
var RateLimitCooldown = []time.Duration{
	60 * time.Second,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

// CooldownFor 返回升级到第 level 档（1-based）对应的冷却时长；超出封顶取最后一档。
func CooldownFor(level int) time.Duration {
	if level <= 0 {
		level = 1
	}
	if level > len(RateLimitCooldown) {
		level = len(RateLimitCooldown)
	}
	return RateLimitCooldown[level-1]
}

// Failure 是适配器返回的错误分类结果（原始状态码/文本落库存档，便于归因）。
type Failure struct {
	Kind    string
	Account string // 失败归属账号（p115 / quark）；空则按任务类型取默认
	Status  int
	Body    string
	Err     error
	// Write 为 true 表示该失败发生在「写操作」（转存/上传/删除）期间，
	// 写入结果未知：不自动重试，需先核对远端再由人工 Retry。
	Write bool
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return fmt.Sprintf("%s: %v", f.Kind, f.Err)
	}
	return fmt.Sprintf("%s (HTTP %d)", f.Kind, f.Status)
}

// Unwrap 支持 errors.Is/As。
func (f *Failure) Unwrap() error { return f.Err }

// apiCoder 是带业务错误码的错误（netdisk.ErrP115API / ErrQuarkAPI）。
type apiCoder interface{ ErrCode() int }

// apiStatuser 是自带 HTTP 状态码的错误（netdisk.ErrQuarkAPI）。
type apiStatuser interface{ HTTPStatus() int }

func errorCode(err error) int {
	var c apiCoder
	if errors.As(err, &c) {
		return c.ErrCode()
	}
	return 0
}

func errorStatus(err error) int {
	var s apiStatuser
	if errors.As(err, &s) {
		return s.HTTPStatus()
	}
	return 0
}

// bodyCode 从响应体 JSON 里取 errno / code（风控信号可能只在响应体里）。
func bodyCode(body string) int {
	trim := strings.TrimSpace(body)
	if !strings.HasPrefix(trim, "{") {
		return 0
	}
	var env struct {
		Errno int `json:"errno"`
		Code  int `json:"code"`
	}
	if json.Unmarshal([]byte(trim), &env) != nil {
		return 0
	}
	if env.Errno != 0 {
		return env.Errno
	}
	return env.Code
}

// 115 / 夸克风控与鉴权信号（社区实测的保守集合，非官方阈值）：
//   - 鉴权失效：HTTP 401、业务码 99 / 990001 / 401、911（滑块/人工验证码），或响应提到未登录/验证码；
//   - 限流拦截：HTTP 429 / 405（WAF）/ 418、业务码 590075 / 770004，或响应提到风控/频繁/稍后再试。
//
// 普通 403 不直接升级为鉴权失效（CDN 不带 cookie 回 403 不代表登录态失效），除非响应体明确提示未登录。
func ClassifyError(status int, body string, err error) *Failure {
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	if status == 0 {
		status = errorStatus(err)
	}
	code := errorCode(err)
	if code == 0 {
		code = bodyCode(body)
	}
	low := strings.ToLower(body + " " + errText(err))
	kind := FailUnknown
	switch {
	case code == 99 || code == 990001 || code == 401 || code == 911 || status == 401 ||
		strings.Contains(low, "http 401") ||
		strings.Contains(low, "未登录") || strings.Contains(low, "请登录") ||
		strings.Contains(low, "登录失效") || strings.Contains(low, "重新登录") ||
		strings.Contains(low, "验证码") || strings.Contains(low, "人工验证") ||
		strings.Contains(low, "captcha") || strings.Contains(low, "滑块"):
		kind = FailAuthInvalid
	case code == 590075 || code == 770004 || code == 429 || code == 405 || code == 418 ||
		status == 429 || status == 405 || status == 418 ||
		strings.Contains(low, "http 429") || strings.Contains(low, "http 405") ||
		strings.Contains(low, "http 418") ||
		strings.Contains(low, "风控") || strings.Contains(low, "频繁") ||
		strings.Contains(low, "too many") || strings.Contains(low, "rate limit") ||
		strings.Contains(low, "访问受限") || strings.Contains(low, "操作过快") ||
		strings.Contains(low, "稍后再试"):
		kind = FailRateLimit
	case status == 404 || status == 410 || code == 50015:
		kind = FailNotFound
	case status == 409:
		kind = FailConflict
	}
	return &Failure{Kind: kind, Status: status, Body: body, Err: err}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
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

// MarkWrite 标记该失败发生在写操作期间（保留分类与账号，置 Write=true）。
func MarkWrite(err error) error {
	if err == nil {
		return nil
	}
	f := ClassifyError(0, "", err)
	nf := *f
	nf.Write = true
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
	// UploadFile 把完整文件内容上传到 targetPath（115 极简路径：整文件单请求，≤5GiB，不支持按片续传）。
	UploadFile(ctx context.Context, targetPath string, size int64, r io.Reader) error
	// UploadFileMultipart 用 115 正式上传协议（4.0 秒传预检 + OSS 分片）上传本地暂存文件（>5GiB 大文件用）。
	UploadFileMultipart(ctx context.Context, targetPath, localPath string, size int64) error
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

// Baidu 是百度客户端适配器契约（BR-2，百度只做中转；与夸克同接口）。
type Baidu interface {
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
