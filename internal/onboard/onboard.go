// Package onboard 实现 BR-6 客户端接入：唯一推荐接入地址、客户端矩阵、接入手册、
// 配置片段与二维码数据（可扫描内容 = 入口地址）。
package onboard

import (
	"fmt"
	"strings"
)

// ClientProfile 是一种客户端类型的接入配置。
type ClientProfile struct {
	Device string   `json:"device"`
	Client string   `json:"client"`
	Note   string   `json:"note"`
	Steps  []string `json:"steps"`
}

// Info 是接入信息页的数据。
type Info struct {
	RecommendedBaseURL string          `json:"recommended_base_url"` // 中枢入口 + /emby
	NativeEmbyURL      string          `json:"native_emby_url"`      // 不推荐，仅说明差异
	LANURL             string          `json:"lan_url"`
	WanURL             string          `json:"wan_url"`
	QRPayload          string          `json:"qr_payload"`
	DiffNote           string          `json:"diff_note"`
	Profiles           []ClientProfile `json:"profiles"`
	Matrix             [][]string      `json:"matrix"`
	AuthNote           string          `json:"auth_note"`
}

// Build 生成接入信息（BR-6.1–BR-6.5）。
func Build(entryBase, lanBase, wanBase, nativeEmbyBase string) Info {
	rec := strings.TrimRight(entryBase, "/") + "/emby"
	info := Info{
		RecommendedBaseURL: rec,
		NativeEmbyURL:      nativeEmbyBase,
		LANURL:             strings.TrimRight(lanBase, "/") + "/emby",
		WanURL:             strings.TrimRight(wanBase, "/") + "/emby",
		QRPayload:          rec,
		DiffNote: "推荐地址走中枢入口 /emby（原样透传 302，不代理 115 流量，入口层不覆盖 Emby 认证）；" +
			"Emby 原生 :8096 不对外推荐；旧 MP 的 :18096 入口随 MP 下线废弃。",
		AuthNote: "客户端使用 Emby 自己的账号密码/令牌（BR-10.3）；中枢自有页面另走中枢会话。MEDIA 库只有一套，外网只切入口地址。",
	}
	info.Profiles = []ClientProfile{
		{
			Device: "iOS / macOS", Client: "SenPlayer",
			Steps: []string{
				"SenPlayer → 添加媒体服务器 → Emby",
				"服务器地址手填：" + rec + "（自动发现 SSDP 不可用，必须手填）",
				"用户名/密码：Emby 账号",
				"保存后进入媒体库，点开任意条目确认能起播并可拖动",
			},
		},
		{
			Device: "PC", Client: "Emby 客户端（破解版）",
			Steps: []string{
				"添加服务器 → 手填：" + rec,
				"使用 Emby 账号登录；不限制、不干预客户端类型（BR-6.2）",
			},
		},
		{
			Device: "Android / 平板 / 电视 / Apple TV", Client: "任意支持 Emby 协议的客户端",
			Steps: []string{
				"任意支持 Emby 协议的客户端均可接入，不做白名单（BR-6.2）",
				"添加服务器 → 手填：" + rec,
				"家外时改用：" + info.WanURL + "（同一库，只换地址）",
				"起播不转码，播放流量由客户端直连 115（不经过 frp/入口）",
			},
		},
	}
	info.Matrix = [][]string{
		{"设备", "客户端", "地址"},
		{"iOS / macOS", "SenPlayer", rec},
		{"PC", "Emby 客户端（破解版）", rec},
		{"Android/平板/电视/Apple TV", "不限（Emby 协议）", rec},
		{"家外任意设备", "不限", info.WanURL},
	}
	return info
}

// Snippet 生成客户端配置片段（文本，可直接复制）。
func (i Info) Snippet() string {
	var b strings.Builder
	b.WriteString("服务器地址（唯一推荐）: " + i.RecommendedBaseURL + "\n")
	b.WriteString("局域网: " + i.LANURL + "\n")
	b.WriteString("家外: " + i.WanURL + "\n")
	b.WriteString("协议: Emby\n")
	b.WriteString("认证: Emby 账号密码\n")
	return b.String()
}

// ValidatePath 校验 BR-6 硬要求：/emby/* 路径必须由 Emby 自行认证（入口层不覆盖）。
func ValidatePath(path string) error {
	if !strings.HasPrefix(path, "/emby") {
		return fmt.Errorf("onboard: %s 不是 Emby 协议路径", path)
	}
	return nil
}
