package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// EmbyCheck 是一次 V-1 探测（Emby 播放入口 → 302 → 直链拉流）的完整结果。
type EmbyCheck struct {
	PlayURLMasked  string      `json:"play_url_masked"`
	ExpectedMasked string      `json:"expected_masked,omitempty"`
	First          LinkResult  `json:"first"`
	LocationFull   string      `json:"-"` // 解析后的完整 Location（含原值，不进 JSON）
	LocationMasked string      `json:"location_masked,omitempty"`
	LocationMatch  bool        `json:"location_match"`
	LocationOnEmby bool        `json:"location_on_emby"`
	Followed       *LinkResult `json:"followed,omitempty"`
	Notes          []string    `json:"notes,omitempty"`
	Passed         bool        `json:"passed"`
}

// BuildEmbyStreamURL 构造 Emby 的直通播放请求地址（static=true 表示不转码）。
// 真正的客户端请求可能还带 MediaSourceId / DeviceId 等参数，可用 --play-url 覆盖。
func BuildEmbyStreamURL(base, itemID, apiKey string) string {
	base = strings.TrimRight(base, "/")
	u := fmt.Sprintf("%s/emby/Videos/%s/stream?static=true", base, itemID)
	if apiKey != "" {
		u += "&api_key=" + url.QueryEscape(apiKey)
	}
	return u
}

// CheckEmby 探测 Emby 播放入口：首个响应是否 302、Location 是否等于 .strm 原文、
// Location 是否指回 Emby 自身（= 经 Emby 中转）、跟随 Location 后能否 Range 拉流。
func CheckEmby(ctx context.Context, playURL, expectedURL string, opts Options) EmbyCheck {
	out := EmbyCheck{PlayURLMasked: Mask(playURL)}
	if expectedURL != "" {
		out.ExpectedMasked = Mask(expectedURL)
	}
	firstOpts := opts
	firstOpts.NoFollow = true
	// 首个响应只看跳转，不带 Range 也带（不影响），但显式清掉避免误判
	firstOpts.Range = "none"
	out.First = ProbeURL(ctx, playURL, firstOpts)

	if !isRedirect(out.First.Status) || out.First.LocationMasked == "" {
		out.Notes = append(out.Notes, fmt.Sprintf("首个响应不是重定向（status=%d），无法验证 302 链路", out.First.Status))
		return out
	}

	// 解析 Location（可能是相对路径）
	rawLoc := out.First.LocationRaw
	if rawLoc == "" {
		out.Notes = append(out.Notes, "拿不到原始 Location，无法跟随")
		return out
	}
	loc := resolveLocation(playURL, rawLoc)
	out.LocationFull = loc
	out.LocationMasked = Mask(loc)

	playHost := hostOf(playURL)
	locHost := hostOf(loc)
	out.LocationOnEmby = playHost != "" && locHost == playHost

	if expectedURL != "" {
		out.LocationMatch = normalizeURL(loc) == normalizeURL(expectedURL)
		if !out.LocationMatch {
			out.Notes = append(out.Notes, "Location 与 .strm 原文不一致（可能是签名/时效变化或转封装）")
		}
	}

	followed := ProbeURL(ctx, loc, opts)
	out.Followed = &followed

	var fails []string
	if !out.LocationMatch && expectedURL != "" {
		fails = append(fails, "Location≠.strm")
	}
	if out.LocationOnEmby {
		fails = append(fails, "Location 指回 Emby（经中转）")
	}
	if !followed.Playable() {
		fails = append(fails, "跟随拉流不可播")
	}
	if !followed.RangeOK() {
		fails = append(fails, "无 Range 206")
	}
	out.Passed = len(fails) == 0
	if !out.Passed {
		out.Notes = append(out.Notes, "未通过项："+strings.Join(fails, "、"))
	}
	return out
}

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

func hostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func resolveLocation(base, loc string) string {
	bu, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return loc
	}
	lu, err := url.Parse(strings.TrimSpace(loc))
	if err != nil {
		return loc
	}
	return bu.ResolveReference(lu).String()
}

// normalizeURL 用于比较：去首尾空白、去末尾换行。
func normalizeURL(s string) string {
	return strings.TrimSpace(s)
}
