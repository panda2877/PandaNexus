package search

import (
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
)

// 链接解析与归一化辅助（BR-1.3 / §2.3 / §5）。集中在这里供 ParsePastedLink、
// 归一化、适配器解析复用。

var (
	magnetInlineRe = regexp.MustCompile(`(?i)magnet:\?[^\s<>"'\p{Han}，。；、（）【】]+`)
	urlInlineRe    = regexp.MustCompile(`(?i)https?://[^\s<>"'\p{Han}，。；、（）【】]+`)
	btihRe         = regexp.MustCompile(`(?i)urn:btih:([a-z0-9]+)`)
	extractCodeRe  = regexp.MustCompile(`(?i)(?:提取码|提取碼|提取密码|访问码|訪問碼|密码|密碼)\s*[:：=]?\s*([a-z0-9]{4,12})`)
	pwdQueryRe     = regexp.MustCompile(`(?i)[?&]pwd=([a-z0-9]+)`)
	htmlTagRe      = regexp.MustCompile(`(?s)<[^>]*>`)
	htmlAnchorRe   = regexp.MustCompile(`(?is)<a\b[^>]*href\s*=\s*["']([^"']+)["'][^>]*>(.*?)</a>`)
	magnetInTextRe = regexp.MustCompile(`(?i)magnet:\?[^\s<>"'，。；、（）【】]+`)
	urlInTextRe    = regexp.MustCompile(`(?i)https?://[^\s<>"'，。；、（）【】]+`)
	torrentInText  = regexp.MustCompile(`(?i)https?://[^\s<>"'，。；、（）【】]+\.torrent(?:\?[^\s<>"']*)?`)
)

const supportedForms = "支持：115 / 夸克 / 百度分享链接、磁力、.torrent 链接"

func trimLinkPunct(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), ".,;:!?)]}>\u3002\uff0c;\uff1b\u3001\uff09\u3011\u300d\uff02'\"")
}

func normalizeInfoHash(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) == 40 && isHexString(s) {
		return s, true
	}
	if len(s) == 32 {
		b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(raw)))
		if err == nil && len(b) == 20 {
			return hex.EncodeToString(b), true
		}
	}
	return "", false
}

func isHexString(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}

// normalizeMagnetInfohash 把磁力链接中的 btih（hex/base32、大小写）统一改写为小写 hex 40 位。
func normalizeMagnetInfohash(magnet string) string {
	return btihRe.ReplaceAllStringFunc(magnet, func(m string) string {
		sub := btihRe.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		if ih, ok := normalizeInfoHash(sub[1]); ok {
			return "urn:btih:" + ih
		}
		return m
	})
}

func extractInfohashFromMagnet(magnet string) (string, bool) {
	m := btihRe.FindStringSubmatch(magnet)
	if m == nil {
		return "", false
	}
	return normalizeInfoHash(m[1])
}

func extractInfohashFromURL(raw string) (string, bool) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "magnet:") {
		return extractInfohashFromMagnet(raw)
	}
	return "", false
}

// linkClass 是链接识别结果。
type linkClass struct {
	PanType     string // 115 | quark | baidu | other | magnet | torrent
	Landing     string // transfer | offline | display
	DisplayOnly bool
	Provider    string
	Note        string
	Valid       bool
}

// otherNetdiskHosts 是首发按「仅展示」处理的其他网盘域名。
var otherNetdiskHosts = []struct {
	hosts    []string
	provider string
}{
	{[]string{"aliyundrive.com", "alipan.com"}, "阿里云盘"},
	{[]string{"123pan.com", "123pan.cn", "123684.com", "123865.com", "123912.com", "123cloud.cn"}, "123云盘"},
	{[]string{"cloud.189.cn", "189.cn", "ctyun.cn"}, "天翼云盘"},
	{[]string{"lanzou.com", "lanzoui.com", "lanzoux.com", "lanzoub.com", "lanzouc.com", "lanzoue.com", "lanzouf.com", "lanzoug.com", "lanzouh.com", "lanzouj.com", "lanzouk.com", "lanzoum.com", "lanzoup.com", "lanzouq.com", "lanzous.com", "lanzout.com", "lanzouu.com", "lanzouv.com", "lanzouw.com", "lanzouy.com", "lanzouy.com", "lanzn.com"}, "蓝奏云"},
	{[]string{"drive.uc.cn", "fast.uc.cn", "uc.cn"}, "UC网盘"},
	{[]string{"pan.xunlei.com", "xunlei.com"}, "迅雷云盘"},
	{[]string{"caiyun.139.com", "yun.139.com", "139.com"}, "移动云盘"},
	{[]string{"weiyun.com"}, "腾讯微云"},
}

func hostMatches(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// detectURLClass 识别一个已解析的 URL（分享页 / .torrent / 磁力）。
func detectURLClass(u *url.URL) linkClass {
	if u == nil {
		return linkClass{}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "magnet" {
		if _, ok := extractInfohashFromMagnet(u.String()); !ok {
			return linkClass{}
		}
		return linkClass{PanType: "magnet", Landing: LandingOffline, Valid: true}
	}
	if scheme != "http" && scheme != "https" {
		return linkClass{}
	}
	pathLower := strings.ToLower(u.Path)
	if strings.HasSuffix(pathLower, ".torrent") {
		return linkClass{PanType: "torrent", Landing: LandingOffline, Valid: true}
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case hostMatches(host, "115.com") || hostMatches(host, "115cdn.com") || strings.Contains(host, "115"):
		return linkClass{PanType: "115", Landing: LandingTransfer, Valid: true}
	case hostMatches(host, "quark.cn"):
		return linkClass{PanType: "quark", Landing: LandingTransfer, Valid: true}
	case host == "pan.baidu.com" || host == "yun.baidu.com" || host == "eyun.baidu.com":
		return linkClass{
			PanType: "baidu", Landing: LandingDisplay, DisplayOnly: true,
			Provider: "百度网盘", Note: "百度网盘仅做发现，当前不落地", Valid: true,
		}
	}
	for _, item := range otherNetdiskHosts {
		for _, d := range item.hosts {
			if hostMatches(host, d) {
				return linkClass{
					PanType: "other", Landing: LandingDisplay, DisplayOnly: true,
					Provider: item.provider,
					Note:     fmt.Sprintf("识别为%s，暂不支持落地，仅展示", item.provider),
					Valid:    true,
				}
			}
		}
	}
	return linkClass{}
}

// classifyRawURL 对任意候选链接做分类与合法性校验（归一化与适配器共用）。
func classifyRawURL(raw string) linkClass {
	s := strings.TrimSpace(raw)
	if s == "" {
		return linkClass{}
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "magnet:") {
		if _, ok := extractInfohashFromMagnet(s); !ok {
			return linkClass{}
		}
		return linkClass{PanType: "magnet", Landing: LandingOffline, Valid: true}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return linkClass{}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ftp" {
		return linkClass{}
	}
	host := strings.ToLower(u.Hostname())
	pathLower := strings.ToLower(u.Path)
	isTorrent := strings.HasSuffix(pathLower, ".torrent") ||
		(strings.Contains(pathLower, "/download") &&
			(strings.Contains(host, "nyaa") || strings.Contains(host, "mikan") ||
				strings.Contains(host, "acg.rip") || strings.Contains(pathLower, "torrent")))
	if isTorrent {
		return linkClass{PanType: "torrent", Landing: LandingOffline, Valid: true}
	}
	cls := detectURLClass(u)
	if !cls.Valid {
		return linkClass{}
	}
	if cls.PanType != "magnet" && cls.PanType != "torrent" && !isLikelySharePath(u) {
		return linkClass{}
	}
	return cls
}

func landingForPanType(panType string) string {
	switch panType {
	case "115", "quark":
		return LandingTransfer
	case "magnet", "torrent":
		return LandingOffline
	case "baidu", "other":
		return LandingDisplay
	default:
		return ""
	}
}

func isDisplayOnlyPanType(panType string) bool {
	return panType == "baidu" || panType == "other"
}

// extractCodeFromURL 从 URL query 中提取提取码（?pwd= 优先，其次 115 的 ?password=）。
func extractCodeFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	q := u.Query()
	for _, key := range []string{"pwd", "password", "passcode"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" && extractCodePlainRe.MatchString(v) {
			return strings.ToLower(v)
		}
	}
	return ""
}

func cleanExtractCode(raw string) string {
	if m := extractCodeRe.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	if m := pwdQueryRe.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	return ""
}

// extractTargetLink 从一段文本（RSS description / HTML 文本）里挑出第一个有效目标链接。
func extractTargetLink(text string) (string, linkClass) {
	if text == "" {
		return "", linkClass{}
	}
	// 先磁力，再 .torrent，再普通 URL。
	for _, m := range magnetInTextRe.FindAllString(text, -1) {
		link := trimLinkPunct(m)
		cls := classifyRawURL(link)
		if cls.Valid {
			return link, cls
		}
	}
	for _, m := range torrentInText.FindAllString(text, -1) {
		link := trimLinkPunct(m)
		cls := classifyRawURL(link)
		if cls.Valid {
			return link, cls
		}
	}
	for _, m := range urlInTextRe.FindAllString(text, -1) {
		link := trimLinkPunct(m)
		cls := classifyRawURL(link)
		if cls.Valid {
			return link, cls
		}
	}
	return "", linkClass{}
}

func stripHTML(s string) string {
	s = html.UnescapeString(htmlTagRe.ReplaceAllString(s, " "))
	return collapseSpace(s)
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}
