package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrP115RateLimited 表示 115 响应命中风控限流特征（HTTP 429/405/418，或响应体含风控关键字）。
var ErrP115RateLimited = errors.New("netdisk: 115 触发风控限流")

// SpaceInfo 是 115 网盘空间配额（字节）。
type SpaceInfo struct {
	Total int64
	Used  int64
	Free  int64 // 接口未返回时按 total-used 推导
}

// Space 查询 115 空间配额（只读）。
//
// ⚠ 端点与字段均为推断（按 115 webapi 惯例选 GET {webBase}/user/space?t=<unix秒>，
// 字段候选见 internal/netdisk/quota_parse.go），**待 M-11 真机验证**：
// 真机若返回结构不同（例如 /files/space 或 /user/info 才是配额接口），改本函数即可，
// 解析不到 total/used 时一律返回 error，由容量服务记 no_signal，绝不伪造 0。
func (p *P115) Space(ctx context.Context, cookie string) (SpaceInfo, error) {
	u := p.webBase() + "/user/space?t=" + strconv.FormatInt(time.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return SpaceInfo{}, err
	}
	p.setWebHeaders(req, cookie, "")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return SpaceInfo{}, fmt.Errorf("netdisk: 115 配额请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if p115RateLimited(resp.StatusCode, body) {
		return SpaceInfo{}, fmt.Errorf("%w: HTTP %d", ErrP115RateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return SpaceInfo{}, fmt.Errorf("netdisk: 115 配额 HTTP %d: %s", resp.StatusCode, snippet(body))
	}
	var env struct {
		State   json.RawMessage `json:"state"`
		Errno   any             `json:"errno"`
		Code    any             `json:"code"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return SpaceInfo{}, fmt.Errorf("netdisk: 115 配额响应解析失败: %w", err)
	}
	ok, present := p115StateOK(env.State)
	code := intOf(env.Code)
	if code == 0 {
		code = intOf(env.Errno)
	}
	if (present && !ok) || code != 0 {
		msg := env.Error
		if msg == "" {
			msg = env.Message
		}
		if msg == "" {
			msg = env.Msg
		}
		if msg == "" {
			msg = snippet(body)
		}
		return SpaceInfo{}, &ErrP115API{Code: code, Msg: msg}
	}
	total, used, free, parsed := parseQuotaFields(env.Data)
	if !parsed {
		// 端点或字段可能已变更：明确报错（no_signal），不返回 0 冒充真实容量。
		return SpaceInfo{}, fmt.Errorf("netdisk: 115 配额字段解析失败（端点与字段为推断，待 M-11 真机验证）: %s", snippet(body))
	}
	return SpaceInfo{Total: total, Used: used, Free: free}, nil
}

// p115StateOK 解析 115 包络的 state（bool / 0/1 / "true"）。present=false 表示响应没带 state 字段。
func p115StateOK(raw json.RawMessage) (ok bool, present bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false, false
	}
	switch s {
	case "true", `"true"`, "1", `"1"`:
		return true, true
	case "false", `"false"`, "0", `"0"`:
		return false, true
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	return false, true
}

// p115RateLimited 判断 115 响应是否命中风控限流特征
// （与 internal/organize 的 isP115RateLimit 同口径：HTTP 429/405/418 或响应体关键字）。
func p115RateLimited(status int, body []byte) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusMethodNotAllowed, http.StatusTeapot:
		return true
	}
	text := string(body)
	for _, needle := range []string{"590075", "770004", "911", "频繁", "稍后再试", "风控"} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}
