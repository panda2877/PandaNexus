package search

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 来源适配器工厂（BR-1.2 可插拔来源）。
// 已知 kind：dmhy / mikan / acgrip / nyaa / anibt / rss / tg-channel / site / bt4g / magnet /
// panhub / melost / quark4k / dyyjv / pansearch / ouge / wanou。
// 未知 kind 记录日志后忽略，不让整个来源列表构建失败。

func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

type rssKindConfig struct {
	defaultURL       string
	keywordParam     string
	noMagnetFromHash bool
	preferTorrent    bool
}

func buildSources(specs []SourceSpec, client *http.Client) []Source {
	if client == nil {
		client = defaultHTTPClient()
	}
	out := make([]Source, 0, len(specs))
	for _, spec := range specs {
		spec.Name = strings.TrimSpace(spec.Name)
		if spec.Name == "" {
			log.Printf("search: 忽略无名称的来源配置 kind=%s", spec.Kind)
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(spec.Kind))
		meta := SourceMeta{
			Name:     spec.Name,
			Kind:     "site",
			Priority: spec.Priority,
			Tags:     spec.Tags,
			Enabled:  spec.Enabled,
		}
		switch kind {
		case "tg-channel", "animegarden", "panhub", "melost", "quark4k", "dyyjv", "pansearch", "ouge", "wanou":
			meta.Kind = kind
		}

		var src Source
		switch kind {
		case "dmhy":
			src = newRSSSource(meta, client, spec, rssKindConfig{
				defaultURL:   "https://share.dmhy.org/topics/rss/rss.xml",
				keywordParam: "keyword",
			})
		case "mikan":
			// 蜜柑只给 .torrent 直链（魔改种子，无可靠 infohash），不硬拼磁力。
			src = newRSSSource(meta, client, spec, rssKindConfig{
				defaultURL:       "https://mikanani.me/RSS/Search",
				keywordParam:     "searchstr",
				noMagnetFromHash: true,
				preferTorrent:    true,
			})
		case "acgrip":
			src = newRSSSource(meta, client, spec, rssKindConfig{
				defaultURL:   "https://acg.rip/.xml",
				keywordParam: "term",
			})
		case "nyaa":
			src = newRSSSource(meta, client, spec, rssKindConfig{
				defaultURL:    "https://nyaa.si/?page=rss",
				keywordParam:  "q",
				preferTorrent: true,
			})
		case "anibt":
			// 实测 2026-12-28：旧默认 https://anibt.net/rss 与 /api/torznab 均 404；
			// 真实端点来自 Prowlarr v11 定义（definitions/v11/anibt.yml）并经直连验证：
			// https://anibt.net/rss/magnets.xml（RSS 2.0 + anibt 命名空间扩展，关键词参数 q）。
			src = newRSSSource(meta, client, spec, rssKindConfig{
				defaultURL:    "https://anibt.net/rss/magnets.xml",
				keywordParam:  "q",
				preferTorrent: true,
			})
		case "rss":
			src = newRSSSource(meta, client, spec, rssKindConfig{keywordParam: "q"})
		case "tg-channel":
			src = newTGChannelSource(meta, client, spec)
		case "animegarden":
			src = newAnimeGardenSource(meta, client, spec)
		case "site":
			src = newHTMLSource(meta, client, spec, "")
		case "bt4g":
			src = newHTMLSource(meta, client, spec, "https://bt4gprx.com/search")
		case "magnet":
			src = newHTMLSource(meta, client, spec, "https://bt4gprx.com/search")
		case "panhub", "melost", "quark4k", "dyyjv", "pansearch", "ouge", "wanou":
			src = newPanHubSource(meta, client, spec, kind)
		default:
			log.Printf("search: 未知来源 kind %q（来源 %s），已忽略", spec.Kind, spec.Name)
			continue
		}
		if src == nil {
			continue
		}
		out = append(out, src)
	}
	return out
}

func withQueryParam(base, param, keyword string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if param != "" && keyword != "" {
		q.Set(param, keyword)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func expandKeywordPlaceholder(base, keyword string) (string, bool) {
	if !strings.Contains(base, "{keyword}") {
		return base, false
	}
	return strings.ReplaceAll(base, "{keyword}", url.QueryEscape(keyword)), true
}

// httpGet 发起带回 context 的 GET 请求；非 200 视为失败（BR-1 §4）。
func httpGet(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("search: 构造请求 %s: %w", endpoint, err)
	}
	req.Header.Set("User-Agent", "PandaNexus/1.0 (BR-1 source fetcher)")
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("search: 请求 %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return nil, fmt.Errorf("search: %s 返回 HTTP %d", endpoint, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("search: 读取 %s: %w", endpoint, err)
	}
	return body, nil
}

func resolveRef(baseURL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	if u.IsAbs() {
		return ref
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ref
	}
	return base.ResolveReference(u).String()
}

func filterItemsByKeyword(items []Item, keyword string) []Item {
	kw := strings.ToLower(strings.TrimSpace(keyword))
	if kw == "" {
		return items
	}
	tokens := strings.Fields(kw)
	out := make([]Item, 0, len(items))
	for _, it := range items {
		title := strings.ToLower(it.Title)
		if strings.Contains(title, kw) {
			out = append(out, it)
			continue
		}
		all := true
		for _, t := range tokens {
			if !strings.Contains(title, t) {
				all = false
				break
			}
		}
		if all {
			out = append(out, it)
		}
	}
	return out
}
