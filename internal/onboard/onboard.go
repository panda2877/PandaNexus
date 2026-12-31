// Package onboard 实现 BR-6 客户端接入：唯一推荐接入地址、客户端矩阵、接入手册、
// 配置片段与二维码数据（可扫描内容 = 推荐接入地址）。
package onboard

import (
	"fmt"
	"net/url"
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
	RecommendedBaseURL string          `json:"recommended_base_url"` // 中枢入口 + /emby（公网入口）
	NativeEmbyURL      string          `json:"native_emby_url"`      // 不推荐，仅说明差异
	LANURL             string          `json:"lan_url"`              // 局域网接入地址（入口 + /emby）
	WanURL             string          `json:"wan_url"`              // 家外接入地址（入口 + /emby）
	QRPayload          string          `json:"qr_payload"`           // 二维码内容 = RecommendedBaseURL
	DiffNote           string          `json:"diff_note"`            // 与原生 Emby 地址的差异说明
	Profiles           []ClientProfile `json:"profiles"`             // 各设备接入步骤
	Matrix             [][]string      `json:"matrix"`               // 设备/客户端/地址矩阵
	AuthNote           string          `json:"auth_note"`            // 认证口径说明
	CommonNotes        []string        `json:"common_notes"`         // 地址硬要求
	Checklist          []string        `json:"checklist"`            // 5 分钟自测清单
}

// Build 生成接入信息（BR-6.1–BR-6.5）。
func Build(entryBase, lanBase, wanBase, nativeEmbyBase string) Info {
	rec := strings.TrimRight(entryBase, "/") + "/emby"
	lan := strings.TrimRight(lanBase, "/") + "/emby"
	wan := strings.TrimRight(wanBase, "/") + "/emby"
	info := Info{
		RecommendedBaseURL: rec,
		NativeEmbyURL:      nativeEmbyBase,
		LANURL:             lan,
		WanURL:             wan,
		QRPayload:          rec,
		DiffNote: "推荐地址走中枢入口 /emby（原样透传 302，不代理 115 流量，入口层不覆盖 Emby 认证）；" +
			"Emby 原生 :8096 不对外推荐；旧 MP 的 :18096 入口随 MP 下线废弃。",
		AuthNote: "/emby 路径的认证由 Emby 自己负责（客户端填 Emby 账号密码/令牌）；" +
			"公网入口匿名 GET /emby/Users/Public 返回空列表（有密码用户不列出），必须手输用户名和密码；" +
			"中枢自有页面（/onboard 等）走中枢自己的会话；媒体库只有一套，家外只换入口地址。",
		CommonNotes: []string{
			"地址末尾必须带且只带一层 /emby（不要写成 /emby/emby/...）",
			"不要写 :8096（原生 Emby）或 :18096（旧 MP 已废弃）",
			"漏掉 /emby 的症状：看到的是中枢自己的登录页，而不是 Emby 登录页",
			"不要依赖自动发现（SSDP 只有绿联 agent 应答，自动发现失效），必须手填地址",
			"连上后可匿名访问 GET <地址>/System/Info/Public，核对 ServerId/版本与本实例一致",
			"客户端保存后确认能看到「电影」库，点开条目能起播并可拖动",
		},
	}
	threeCol := "有的版本分「主机 / 端口 / 路径」三栏："
	if h, p := hostPortFromURL(wan); h != "" && p != "" {
		threeCol += "主机填 " + h + "，端口填 " + p + "，路径填 /emby；没有路径栏就贴完整地址"
	} else {
		threeCol += "主机填入口地址中的主机名，端口填入口端口，路径填 /emby；没有路径栏就贴完整地址"
	}
	info.Profiles = []ClientProfile{
		{
			Device: "iOS / macOS", Client: "SenPlayer",
			Note: "添加服务器选 Emby（不要选 Jellyfin）",
			Steps: []string{
				"SenPlayer → 添加服务器 → 选择 Emby（不要选 Jellyfin）",
				"地址手填：" + rec + "（家外）/ " + lan + "（家内）；自动发现 SSDP 不可用，必须手填",
				threeCol,
				"不要写成 /emby/emby/...：客户端自动补前缀时改用单栏完整地址，并核对最终请求路径只有一层 /emby",
				"用户名填 panda，密码手输（公网入口不列用户）",
				"保存后确认看到「电影」库，点开任意条目能起播并可拖动",
			},
		},
		{
			Device: "PC", Client: "Emby 客户端（破解版）",
			Note: "不干预、不限制客户端类型",
			Steps: []string{
				"添加服务器 → 手填：" + rec,
				"使用 Emby 账号（panda + 密码）登录",
				"不干预、不限制客户端类型（BR-6.2）",
			},
		},
		{
			Device: "Android / 平板 / 电视 / Apple TV", Client: "任意支持 Emby 协议的客户端",
			Note: "不设白名单；官方 App 不推荐",
			Steps: []string{
				"任意支持 Emby 协议的客户端均可接入，不做白名单（官方 App 不推荐，BR-6.2）",
				"添加服务器 → 手填：" + rec + "（自动发现失效，不要用自动发现）",
				"家外时改用：" + wan + "（同一库，只换地址）",
				"播放流量由客户端直连 115（不经过 frp/入口），不转码",
			},
		},
	}
	info.Matrix = [][]string{
		{"设备", "客户端", "地址"},
		{"iOS / macOS", "SenPlayer", rec},
		{"PC", "Emby 客户端（破解版）", rec},
		{"Android/平板/电视/Apple TV", "不限（Emby 协议）", rec},
		{"家外任意设备", "不限", wan},
		{"局域网", "不限", lan},
	}
	info.Checklist = []string{
		"地址末尾带且只带一层 /emby",
		"匿名 GET <地址>/System/Info/Public 返回 200，且 ServerId 与原生 Emby 一致",
		"漏 /emby 时得到 303 → /login（中枢登录页），说明地址写错",
		"登录后点开条目能起播并拖动",
		"/emby/Sessions 可见客户端会话",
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
	b.WriteString("认证: Emby 账号密码（公网需手输用户名 panda 与密码）\n")
	b.WriteString("路径: 必须带且只带一层 /emby\n")
	b.WriteString("自动发现: 不要用（SSDP 失效，必须手填地址）\n")
	return b.String()
}

// ValidatePath 校验 BR-6 硬要求：/emby/* 路径必须由 Emby 自行认证（入口层不覆盖）。
func ValidatePath(path string) error {
	if !strings.HasPrefix(path, "/emby") {
		return fmt.Errorf("onboard: %s 不是 Emby 协议路径", path)
	}
	return nil
}

// hostPortFromURL 从配置的入口地址中解析主机与端口（供接入手册的「主机/端口/路径」分栏说明随配置变化）。
func hostPortFromURL(raw string) (host, port string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", ""
	}
	port = u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return u.Hostname(), port
}
