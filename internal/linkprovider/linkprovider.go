// Package linkprovider 定义 BR-5 的取链适配器边界。
//
// 方案依据：docs/tech/br-05-library-playback.md §3.1 / §4.1
//   - 真实实现（p115.get_play_url）待 M-2（115 Cookie 接口清单）/ M-6（直链形态实测）回填；
//   - P2 只提供假实现 FakeProvider，用于本机测试与 CLI 演示（不联网、不连真账号）。
package linkprovider

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"pandanexus/internal/strm"
)

// Provider 取链适配器接口。
// Fetch 按文件标识（115 file_id）返回可播放直链与过期时间；
// expireAt 为零值表示「无 expire / 不过期或未知过期」（对应 M-6 分支 A 的无过期形态）。
type Provider interface {
	Fetch(ctx context.Context, fileID string) (url string, expireAt time.Time, err error)
}

// FetchError 表示取链返回了可分类的 HTTP 失败（401/403/404/410/5xx）。
type FetchError struct {
	Status int
	Body   string
}

func (e *FetchError) Error() string {
	return fmt.Sprintf("linkprovider: 取链失败 status=%d body=%q", e.Status, e.Body)
}

// Classify 复用 strm.ClassifyFailure 把取链失败映射到失效类型：
// 401/403 → link_invalid；404/410 → resource_deleted；其余 → unknown。
func (e *FetchError) Classify() string {
	return strm.ClassifyFailure(e.Status, e.Body)
}

// ClassifyError 把任意取链错误映射到失效类型（BR-5 §4.1）。
// 非 FetchError（超时、网络错误等）一律归为 unknown，不算失效。
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	var fe *FetchError
	if errors.As(err, &fe) {
		return fe.Classify()
	}
	return strm.FailureUnknown
}

// FakeScript 是假取链器对单个 file_id 的返回剧本。
type FakeScript struct {
	URL      string        // 成功时返回的直链
	ExpireAt time.Time     // 零值 = 无 expire（空）
	Status   int           // 非 0 时返回 FetchError{Status, Body}
	Body     string        // 失败响应 body（供失败分类）
	Timeout  time.Duration // > 0 时模拟超时：等待 Duration 后返回超时错误（归 unknown）
}

// FakeProvider 可配置的假取链器，仅用于本地测试与演示。
type FakeProvider struct {
	mu      sync.Mutex
	scripts map[string]FakeScript
	def     FakeScript
	calls   map[string]int
}

// NewFake 创建假取链器；def 为未单独配置 file_id 时使用的默认剧本。
func NewFake(def FakeScript) *FakeProvider {
	return &FakeProvider{
		scripts: make(map[string]FakeScript),
		def:     def,
		calls:   make(map[string]int),
	}
}

// SetDefault 设置默认剧本。
func (f *FakeProvider) SetDefault(s FakeScript) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.def = s
}

// SetFile 为指定 file_id 设置剧本（可随时改写，用于演示 URL 变化/失效）。
func (f *FakeProvider) SetFile(fileID string, s FakeScript) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[fileID] = s
}

// Calls 返回指定 file_id 的取链调用次数（测试断言是否发生了重取）。
func (f *FakeProvider) Calls(fileID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[fileID]
}

// Fetch 实现 Provider：按剧本返回固定 URL / 带 expire 的 URL / HTTP 失败 / 超时。
func (f *FakeProvider) Fetch(ctx context.Context, fileID string) (string, time.Time, error) {
	f.mu.Lock()
	f.calls[fileID]++
	s, ok := f.scripts[fileID]
	if !ok {
		s = f.def
	}
	f.mu.Unlock()

	if s.Timeout > 0 {
		timer := time.NewTimer(s.Timeout)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", time.Time{}, ctx.Err()
		case <-timer.C:
			return "", time.Time{}, fmt.Errorf("linkprovider: 模拟超时(%s): %w", s.Timeout, context.DeadlineExceeded)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", time.Time{}, err
	}
	if s.Status != 0 {
		return "", time.Time{}, &FetchError{Status: s.Status, Body: s.Body}
	}
	if s.URL == "" {
		return "", time.Time{}, errors.New("linkprovider: 假剧本未配置 URL")
	}
	return s.URL, s.ExpireAt, nil
}
