// Package embyclient 是中枢调用 Emby 侧接口的极简 HTTP 客户端。
//
// 目前只有一个动作：入库后触发 Emby 扫库
// （BR-5 §6.1「写 .strm 后由中枢调 Emby 库刷新接口」；Emby 4.10.3 的
// POST /Library/Refresh 无参数）。
//
// 与 internal/guard 的 EmbyInspector 相互独立：guard 是只读的不变量巡检，
// 本包是写侧的触发动作，两边不共享代码也不互相依赖。
package embyclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// refreshPath 是 Emby 触发库扫描的接口（Emby 4.10.3，无参数）。
const refreshPath = "/Library/Refresh"

// defaultTimeout 是单次调用的超时上限。
const defaultTimeout = 10 * time.Second

// maxErrBody 是错误信息里保留的响应体字节数上限。
const maxErrBody = 200

// Client 是 Emby 的极简客户端。
type Client struct {
	BaseURL string       // Emby 实例基址，如 http://127.0.0.1:8096
	APIKey  string       // Emby API Key（只出现在 X-Emby-Token 请求头里）
	HTTP    *http.Client // 可注入测试用客户端；nil 时用 10s 超时的默认客户端
}

// New 构造客户端：基址去掉尾部斜杠，HTTP 超时 10s。
func New(baseURL, apiKey string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		HTTP:    &http.Client{Timeout: defaultTimeout},
	}
}

// Refresh 触发 Emby 扫库：POST {base}/Library/Refresh，成功返回 204。
//
// 鉴权用 X-Emby-Token 请求头，不用 api_key 查询参数——查询参数会把密钥带进 URL，
// 而 URL 会出现在 http 客户端的错误文本与日志里。
func (c *Client) Refresh(ctx context.Context) error {
	if c == nil {
		return fmt.Errorf("embyclient: 客户端未初始化")
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return fmt.Errorf("embyclient: 未配置 emby.base_url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+refreshPath, nil)
	if err != nil {
		return fmt.Errorf("embyclient: 构造 %s 请求失败: %w", refreshPath, err)
	}
	if c.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("embyclient: 请求 %s 失败: %w", refreshPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		if snippet := c.scrub(body); snippet != "" {
			return fmt.Errorf("embyclient: %s 返回 HTTP %d: %s", refreshPath, resp.StatusCode, snippet)
		}
		return fmt.Errorf("embyclient: %s 返回 HTTP %d", refreshPath, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return nil
}

// scrub 把错误文本里的 API Key 打码，并裁到 maxErrBody 字节（按 rune 边界，不切碎字符）。
func (c *Client) scrub(b []byte) string {
	s := strings.TrimSpace(string(b))
	if c.APIKey != "" {
		s = strings.ReplaceAll(s, c.APIKey, "***")
	}
	if s == "" {
		return ""
	}
	if len(s) > maxErrBody {
		s = s[:maxErrBody]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
