// Package probe 实现 STRM 播放链路的只读探测工具。
//
// 用途：
//   - M-6：读 .strm 里的 115 直链，记录 URL 结构（只出参数键名与值形态，不落原值）
//   - V-1：探测 Emby 播放入口的 302 跳转，判定 Location 是否等于 .strm 原文、是否经 Emby 中转、Range 能否拉流
//
// 依据：docs/tech/br-05-library-playback.md §2.3 / §4 / §8（V-1、M-6）
// 约束：只读、低频；输出脱敏，不把完整直链写进日志或报告（BR-R5 视同凭据）
package probe

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// URLShape 是 URL 的脱敏结构。
type URLShape struct {
	Scheme     string
	Host       string
	Path       string
	ParamKeys  []string          // 排好序的参数键名
	ParamKind  map[string]string // 键名 → 值形态（不落原值）
	ExpireLike []string          // 命中过期语义的候选键名（仅候选，不预设结论）
}

// Shape 解析 URL 并给出脱敏结构。
func Shape(raw string) (URLShape, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return URLShape{}, errors.New("probe: URL 为空")
	}
	if strings.ContainsAny(raw, "\r\n") {
		return URLShape{}, errors.New("probe: URL 含换行（.strm 必须是单行）")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return URLShape{}, fmt.Errorf("probe: URL 解析失败: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return URLShape{}, fmt.Errorf("probe: 非 http(s) URL: scheme=%q", u.Scheme)
	}
	sh := URLShape{
		Scheme:    u.Scheme,
		Host:      u.Host,
		Path:      u.Path,
		ParamKind: map[string]string{},
	}
	for k, vs := range u.Query() {
		sh.ParamKeys = append(sh.ParamKeys, k)
		v := ""
		if len(vs) > 0 {
			v = vs[0]
		}
		sh.ParamKind[k] = kindOf(v)
		if expireLikeKey(k) {
			sh.ExpireLike = append(sh.ExpireLike, k)
		}
	}
	sort.Strings(sh.ParamKeys)
	sort.Strings(sh.ExpireLike)
	return sh, nil
}

// Mask 把 URL 的 query 值替换成长度标记：scheme://host/path?key=<32>&k2=<10>。
// 路径保留（便于核对是否同一文件），query 原值一律不出现。
func Mask(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "<unparsable>"
	}
	var parts []string
	for k, vs := range u.Query() {
		v := ""
		if len(vs) > 0 {
			v = vs[0]
		}
		parts = append(parts, fmt.Sprintf("%s=<%d>", k, len(v)))
	}
	sort.Strings(parts)
	out := u.Scheme + "://" + u.Host + u.Path
	if len(parts) > 0 {
		out += "?" + strings.Join(parts, "&")
	}
	return out
}

// ParamSummary 生成「参数键名(形态)」的一行摘要。
func (s URLShape) ParamSummary() string {
	if len(s.ParamKeys) == 0 {
		return "（无 query 参数）"
	}
	parts := make([]string, 0, len(s.ParamKeys))
	for _, k := range s.ParamKeys {
		parts = append(parts, fmt.Sprintf("%s(%s)", k, s.ParamKind[k]))
	}
	return strings.Join(parts, ", ")
}

func kindOf(v string) string {
	if v == "" {
		return "empty"
	}
	allDigits := true
	allHex := true
	for _, r := range v {
		if r < '0' || r > '9' {
			allDigits = false
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			allHex = false
		}
	}
	switch {
	case allDigits && (len(v) == 10 || len(v) == 13):
		return fmt.Sprintf("unix_ts(%d)", len(v))
	case allHex && len(v) >= 16:
		return fmt.Sprintf("hex(%d)", len(v))
	case allDigits:
		return fmt.Sprintf("num(%d)", len(v))
	default:
		return fmt.Sprintf("str(%d)", len(v))
	}
}

func expireLikeKey(k string) bool {
	lk := strings.ToLower(k)
	if lk == "t" {
		return true // 习惯上 t 常作时间戳，列为候选（仅候选，不预设结论）
	}
	for _, s := range []string{"expire", "expires", "exp", "deadline", "valid", "ttl", "timeout"} {
		if strings.Contains(lk, s) {
			return true
		}
	}
	return false
}

// IsLikelyBase64 判断是否像 base64（仅用于形态归类，不参与判定）。
func IsLikelyBase64(v string) bool {
	if len(v) < 16 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "="))
	return err == nil
}
