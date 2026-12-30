package search

import (
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// HTML 类来源适配器：通用站点 / 综合磁力站（bt4g 等）/ TG 频道网页抓取（尽力而为）。

var (
	tgMessageRe    = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*tgme_widget_message_text[^"]*"[^>]*>(.*?)</div>`)
	datetimeAttrRe = regexp.MustCompile(`(?i)datetime="([^"]+)"`)
)

type htmlSource struct {
	meta            SourceMeta
	client          *http.Client
	baseURL         string
	keywordParam    string
	fullMode        bool
	filterByKeyword bool
}

func newHTMLSource(meta SourceMeta, client *http.Client, spec SourceSpec, defaultURL string) Source {
	base := strings.TrimSpace(spec.URL)
	if base == "" {
		base = defaultURL
	}
	if base == "" {
		log.Printf("search: 来源 %s 缺少 URL，已忽略", meta.Name)
		return nil
	}
	param := "q"
	fullMode := false
	filter := false
	if opts := spec.Options; opts != nil {
		if v, ok := opts["keyword_param"]; ok {
			param = v
		}
		switch strings.ToLower(strings.TrimSpace(opts["mode"])) {
		case "full", "filter_only", "all":
			fullMode = true
			filter = true
		}
		if v := strings.ToLower(strings.TrimSpace(opts["filter"])); v == "1" || v == "true" || v == "yes" {
			filter = true
		}
	}
	if param == "" {
		fullMode = true
		filter = true
	}
	return &htmlSource{
		meta:            meta,
		client:          client,
		baseURL:         base,
		keywordParam:    param,
		fullMode:        fullMode,
		filterByKeyword: filter,
	}
}

func (s *htmlSource) Meta() SourceMeta { return s.meta }

func (s *htmlSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
	kw := strings.TrimSpace(keyword)
	endpoint := s.baseURL
	if expanded, ok := expandKeywordPlaceholder(s.baseURL, kw); ok {
		endpoint = expanded
	} else if !s.fullMode && s.keywordParam != "" && kw != "" {
		var err error
		endpoint, err = withQueryParam(s.baseURL, s.keywordParam, kw)
		if err != nil {
			return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
		}
	}
	body, err := httpGet(ctx, s.client, endpoint)
	if err != nil {
		return nil, err
	}
	items, err := parseHTMLItems(s.meta.Name, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	if s.filterByKeyword && kw != "" {
		items = filterItemsByKeyword(items, kw)
	}
	return items, nil
}

func parseHTMLItems(source, baseURL string, body []byte) ([]Item, error) {
	page := string(body)
	if !strings.Contains(page, "<") {
		return nil, fmt.Errorf("响应不是 HTML 页面")
	}
	matches := htmlAnchorRe.FindAllStringSubmatch(page, -1)
	items := make([]Item, 0, len(matches))
	seen := make(map[string]bool)
	for _, m := range matches {
		href := strings.TrimSpace(html.UnescapeString(m[1]))
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
			continue
		}
		resolved := href
		if !strings.HasPrefix(strings.ToLower(href), "magnet:") {
			resolved = resolveRef(baseURL, href)
		}
		cls := classifyRawURL(resolved)
		if !cls.Valid {
			continue
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		title := stripHTML(m[2])
		if title == "" {
			title = ""
		}
		it := Item{
			Title:    title,
			ShareURL: resolved,
			PanType:  cls.PanType,
			Landing:  cls.Landing,
		}
		if strings.HasPrefix(strings.ToLower(resolved), "magnet:") {
			if ih, ok := extractInfohashFromMagnet(resolved); ok {
				it.InfoHash = ih
			}
		}
		items = append(items, it)
	}
	return items, nil
}

// ---- TG 频道网页抓取 ----

type tgChannelSource struct {
	meta         SourceMeta
	client       *http.Client
	baseURL      string
	keywordParam string
	fullMode     bool
}

func newTGChannelSource(meta SourceMeta, client *http.Client, spec SourceSpec) Source {
	raw := strings.TrimSpace(spec.URL)
	if raw == "" {
		if ch := strings.TrimSpace(spec.Options["channel"]); ch != "" {
			raw = ch
		}
	}
	if raw == "" {
		log.Printf("search: tg-channel 来源 %s 缺少频道配置，已忽略", meta.Name)
		return nil
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "https://t.me/" + strings.TrimPrefix(raw, "@")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		log.Printf("search: tg-channel 来源 %s URL 无效: %q", meta.Name, spec.URL)
		return nil
	}
	if strings.Contains(u.Host, "t.me") || strings.Contains(u.Host, "telegram.me") {
		p := strings.TrimRight(u.Path, "/")
		if p == "" || p == "/s" {
			log.Printf("search: tg-channel 来源 %s 缺少频道名", meta.Name)
			return nil
		}
		if !strings.HasPrefix(p, "/s/") {
			p = "/s/" + strings.TrimPrefix(p, "/")
		}
		u.Path = p
		u.Fragment = ""
		raw = strings.TrimRight(u.String(), "/")
	}
	param := "q"
	fullMode := false
	if spec.Options != nil {
		if v, ok := spec.Options["keyword_param"]; ok {
			param = v
		}
		switch strings.ToLower(strings.TrimSpace(spec.Options["mode"])) {
		case "full", "filter_only", "all":
			fullMode = true
		}
	}
	if param == "" {
		fullMode = true
	}
	return &tgChannelSource{
		meta:         meta,
		client:       client,
		baseURL:      raw,
		keywordParam: param,
		fullMode:     fullMode,
	}
}

func (s *tgChannelSource) Meta() SourceMeta { return s.meta }

func (s *tgChannelSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
	kw := strings.TrimSpace(keyword)
	endpoint := s.baseURL
	if !s.fullMode && s.keywordParam != "" && kw != "" {
		var err error
		endpoint, err = withQueryParam(s.baseURL, s.keywordParam, kw)
		if err != nil {
			return nil, fmt.Errorf("search: 构造 TG 来源 %s 请求: %w", s.meta.Name, err)
		}
	}
	body, err := httpGet(ctx, s.client, endpoint)
	if err != nil {
		return nil, err
	}
	page := string(body)
	if !strings.Contains(page, "<") {
		return nil, fmt.Errorf("响应不是 HTML 页面")
	}
	// 频道未开放网页预览时，t.me/s/<频道> 会 302 到频道落地页（标题「Telegram: Contact @xxx」），
	// 页面无任何消息内容。此时必须明确报错（degraded），不能静默返回空结果（BR-R3）。
	if !strings.Contains(page, "tgme_widget_message") && strings.Contains(page, "Telegram: Contact @") {
		return nil, fmt.Errorf("频道未开放网页预览（t.me/s 跳转到频道主页），无法抓取；请换用开放预览的频道")
	}

	items := make([]Item, 0)
	seen := make(map[string]bool)
	locs := tgMessageRe.FindAllStringSubmatchIndex(page, -1)
	if len(locs) > 0 {
		for _, loc := range locs {
			inner := page[loc[2]:loc[3]]
			title := stripHTML(inner)
			extractCode := cleanExtractCode(html.UnescapeString(htmlTagRe.ReplaceAllString(inner, " ")))
			pub := lastDatetimeBefore(page, loc[0], 4000)
			links := extractValidLinks(inner, endpoint)
			if len(links) == 0 {
				rawText := html.UnescapeString(htmlTagRe.ReplaceAllString(inner, " "))
				if link, cls := extractTargetLink(rawText); link != "" && cls.Valid {
					links = append(links, link)
				}
			}
			for _, link := range links {
				if seen[link] {
					continue
				}
				seen[link] = true
				cls := classifyRawURL(link)
				if !cls.Valid {
					continue
				}
				it := Item{
					Title:       title,
					ShareURL:    link,
					PanType:     cls.PanType,
					ExtractCode: extractCode,
					PublishedAt: pub,
					Landing:     cls.Landing,
				}
				if strings.HasPrefix(strings.ToLower(link), "magnet:") {
					if ih, ok := extractInfohashFromMagnet(link); ok {
						it.InfoHash = ih
					}
				}
				items = append(items, it)
			}
		}
		return items, nil
	}

	// 页面结构不同（例如频道预览页）：退化为通用锚点扫描（尽力而为）。
	generic, err := parseHTMLItems(s.meta.Name, endpoint, body)
	if err != nil {
		return nil, err
	}
	for _, it := range generic {
		if seen[it.ShareURL] {
			continue
		}
		seen[it.ShareURL] = true
		items = append(items, it)
	}
	return items, nil
}

func extractValidLinks(fragment, baseURL string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range htmlAnchorRe.FindAllStringSubmatch(fragment, -1) {
		href := strings.TrimSpace(html.UnescapeString(m[1]))
		if href == "" {
			continue
		}
		resolved := href
		if !strings.HasPrefix(strings.ToLower(href), "magnet:") {
			resolved = resolveRef(baseURL, href)
		}
		if seen[resolved] {
			continue
		}
		if !classifyRawURL(resolved).Valid {
			continue
		}
		seen[resolved] = true
		out = append(out, resolved)
	}
	return out
}

func lastDatetimeBefore(page string, pos, window int) string {
	start := pos - window
	if start < 0 {
		start = 0
	}
	if start >= len(page) || pos > len(page) {
		return ""
	}
	segment := page[start:pos]
	matches := datetimeAttrRe.FindAllStringSubmatch(segment, -1)
	if len(matches) == 0 {
		return ""
	}
	return strings.TrimSpace(matches[len(matches)-1][1])
}
