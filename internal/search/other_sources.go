package search

import (
	"net/url"
	"strings"
	"unicode"
)

// 跨来源同一资源提示（BR-1 可选增强）：
// 只做标注（Item.AlsoInSources），不排序、不合并、不去重展示；按来源分组结构保持不变。

// resourceMatchKey 计算「同一资源」判定键（用于跨来源重复判定）：
//  1. 磁力 / 种子有 infohash → 小写归一 infohash；
//  2. 网盘分享链接 → 网盘类型（other 再带 provider）+ 分享码（/s/<code>、/share/<code> 或 surl）；
//  3. 无分享码 / 无 infohash → 退化为规范化标题（去空白/大小写/符号，保留年份数字）。
func resourceMatchKey(it Item) string {
	if it.InfoHash != "" {
		if ih, ok := normalizeInfoHash(it.InfoHash); ok {
			return "ih:" + ih
		}
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(it.ShareURL)), "magnet:") {
		if ih, ok := extractInfohashFromMagnet(it.ShareURL); ok {
			return "ih:" + ih
		}
	}
	if key := shareCodeKey(it); key != "" {
		return key
	}
	if title := normalizedTitleKey(it.Title); title != "" {
		return "title:" + title
	}
	return ""
}

// shareCodeKey 从网盘分享链接提取「网盘类型 + 分享码」判定键；非网盘或取不到分享码返回空。
func shareCodeKey(it Item) string {
	raw := strings.TrimSpace(it.ShareURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	cls := classifyRawURL(raw)
	panType := it.PanType
	if panType == "" {
		panType = cls.PanType
	}
	switch panType {
	case "", "magnet", "torrent":
		return ""
	}
	code := shareCodeFromURL(u)
	if code == "" {
		return ""
	}
	if panType == "other" {
		provider := cls.Provider
		if provider == "" {
			provider = strings.ToLower(u.Hostname())
		}
		return "pan:other:" + provider + ":" + code
	}
	return "pan:" + panType + ":" + code
}

// shareCodeFromURL 从分享链接提取分享码（保留大小写；去除首尾空白与尾斜杠）。
func shareCodeFromURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	clean := make([]string, 0, len(segs))
	for _, s := range segs {
		s = strings.TrimSpace(s)
		if s != "" {
			clean = append(clean, s)
		}
	}
	for i := 0; i < len(clean)-1; i++ {
		if (clean[i] == "s" || clean[i] == "share") && clean[i+1] != "init" {
			return clean[i+1]
		}
	}
	// 百度 /share/init?surl=xxx 形态：分享码在 query 里。
	if q := strings.TrimSpace(u.Query().Get("surl")); q != "" {
		return q
	}
	if len(clean) >= 2 {
		last := clean[len(clean)-1]
		if last != "init" && last != "share" && last != "s" {
			return last
		}
	}
	return ""
}

// normalizedTitleKey 标题归一：去空白、小写、去符号，仅保留字母/数字/CJK（年份数字保留）。
func normalizedTitleKey(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// annotateAlsoInSources 为每个来源分组内的条目标注「其他来源也有」（去重、按结果分组顺序稳定）。
func annotateAlsoInSources(sources []SourceOutcome) {
	type itemKey struct{ si, ii int }
	itemKeys := make([]map[itemKey]string, len(sources))
	keySources := map[string][]string{}
	seen := map[string]map[string]bool{}

	for si := range sources {
		itemKeys[si] = map[itemKey]string{}
		for ii := range sources[si].Items {
			it := &sources[si].Items[ii]
			it.AlsoInSources = nil
			key := resourceMatchKey(*it)
			if key == "" {
				continue
			}
			itemKeys[si][itemKey{si, ii}] = key
			if seen[key] == nil {
				seen[key] = map[string]bool{}
			}
			if !seen[key][sources[si].Source] {
				seen[key][sources[si].Source] = true
				keySources[key] = append(keySources[key], sources[si].Source)
			}
		}
	}

	for si := range sources {
		for ii := range sources[si].Items {
			key, ok := itemKeys[si][itemKey{si, ii}]
			if !ok {
				continue
			}
			own := sources[si].Source
			var others []string
			for _, name := range keySources[key] {
				if name != own {
					others = append(others, name)
				}
			}
			if len(others) > 0 {
				sources[si].Items[ii].AlsoInSources = others
			}
		}
	}
}
