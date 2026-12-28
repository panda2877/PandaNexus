package search

import (
	"crypto/sha1"
	"encoding/hex"
	"net/url"
	"path"
	"regexp"
	"strings"
)

var extractCodePlainRe = regexp.MustCompile(`^[A-Za-z0-9]{4,12}$`)

func isLikelySharePath(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	p := strings.ToLower(u.Path)
	switch {
	case strings.Contains(host, "pan.quark.cn"):
		return strings.HasPrefix(p, "/s/")
	case strings.Contains(host, "pan.baidu.com"):
		return strings.HasPrefix(p, "/s/") || strings.HasPrefix(p, "/share/")
	case strings.Contains(host, "aliyundrive.com"), strings.Contains(host, "alipan.com"):
		return strings.HasPrefix(p, "/s/")
	case strings.Contains(host, "123pan.com"), strings.Contains(host, "123684.com"), strings.Contains(host, "123865.com"):
		return strings.HasPrefix(p, "/s/")
	case strings.Contains(host, "cloud.189.cn"):
		return strings.Contains(p, "share")
	case strings.Contains(host, "caiyun.139.com"):
		return strings.Contains(p, "share")
	case strings.Contains(host, "115.com"):
		return strings.Contains(p, "/s/") || strings.Contains(u.RawQuery, "password") || strings.Contains(u.RawQuery, "pwd") || strings.Contains(p, "/share")
	}
	// 其他网盘：至少要有非根路径或分享痕迹
	return p != "" && p != "/" && (strings.Contains(p, "share") || strings.Contains(p, "/s/") || strings.Contains(p, "file"))
}

// NormalizeItem 归一化并校验单条检索结果；无效（无可用链接/无法分类）返回 false。
func NormalizeItem(source string, it Item) (Item, bool) {
	it.Title = collapseSpace(strings.TrimSpace(it.Title))
	it.ShareURL = strings.TrimSpace(it.ShareURL)
	it.ExtractCode = normalizeCode(it.ExtractCode)
	it.Size = strings.TrimSpace(it.Size)
	it.PublishedAt = strings.TrimSpace(it.PublishedAt)

	if it.InfoHash != "" {
		if ih, ok := normalizeInfoHash(it.InfoHash); ok {
			it.InfoHash = ih
		} else {
			it.InfoHash = ""
		}
	}
	lowerURL := strings.ToLower(it.ShareURL)
	if strings.HasPrefix(lowerURL, "magnet:") {
		ih, ok := extractInfohashFromMagnet(it.ShareURL)
		if !ok {
			if it.InfoHash != "" {
				it.ShareURL = "magnet:?xt=urn:btih:" + it.InfoHash
			} else {
				return Item{}, false
			}
		} else {
			if it.InfoHash == "" {
				it.InfoHash = ih
			}
			it.ShareURL = normalizeMagnetInfohash(it.ShareURL)
		}
	}
	if it.ShareURL == "" {
		if it.InfoHash != "" {
			it.ShareURL = "magnet:?xt=urn:btih:" + it.InfoHash
		} else {
			return Item{}, false
		}
	}

	cls := classifyRawURL(it.ShareURL)
	if !cls.Valid {
		return Item{}, false
	}
	it.PanType = cls.PanType
	it.IsQuark = it.PanType == "quark"
	if it.Landing == "" {
		it.Landing = cls.Landing
	}
	it.Source = source
	if it.Quality == "" {
		it.Quality = QualityFromTitle(it.Title)
	}
	if it.Title == "" {
		it.Title = fallbackItemTitle(it)
	}
	if it.ExtractCode == "" {
		it.ExtractCode = cleanExtractCode(it.Title)
	}
	if it.ExtractCode == "" && it.ShareURL != "" {
		it.ExtractCode = firstNonEmpty(extractCodeFromURL(it.ShareURL), cleanExtractCode(it.ShareURL))
	}
	if it.ItemID == "" {
		it.ItemID = stableItemID(source, it)
	}
	return it, true
}

// NormalizeWithStats 归一化一批结果，返回有效条目与无效条目数。
func NormalizeWithStats(source string, items []Item) ([]Item, int) {
	out := make([]Item, 0, len(items))
	seen := make(map[string]bool, len(items))
	invalid := 0
	for _, raw := range items {
		it, ok := NormalizeItem(source, raw)
		if !ok {
			invalid++
			continue
		}
		key := it.ShareURL
		if it.PanType == "magnet" && it.InfoHash != "" {
			key = "magnet:" + it.InfoHash
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, it)
	}
	return out, invalid
}

func stableItemID(source string, it Item) string {
	h := sha1.Sum([]byte(source + "|" + it.ShareURL + "|" + it.InfoHash + "|" + it.Title))
	return hex.EncodeToString(h[:8])
}

func fallbackItemTitle(it Item) string {
	switch it.PanType {
	case "magnet":
		if len(it.InfoHash) >= 8 {
			return "磁力链接 " + it.InfoHash[:8]
		}
		return "磁力链接"
	case "torrent":
		if u, err := url.Parse(it.ShareURL); err == nil {
			if base := path.Base(u.Path); base != "." && base != "/" && base != "" {
				return base
			}
		}
		return "种子文件"
	case "115":
		return "115 分享链接"
	case "quark":
		return "夸克网盘分享"
	case "baidu":
		return "百度网盘分享"
	default:
		return "网盘分享链接"
	}
}

func normalizeCode(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if code := cleanExtractCode(s); code != "" {
		return code
	}
	if extractCodePlainRe.MatchString(s) {
		return strings.ToLower(s)
	}
	return ""
}
