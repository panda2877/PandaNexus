package search

import (
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// RSS / Atom 类来源适配器：动漫花园、蜜柑、ACG.RIP、Nyaa、AniBT、通用 RSS。
type rssSource struct {
	meta             SourceMeta
	client           *http.Client
	baseURL          string
	keywordParam     string
	fullMode         bool
	filterByKeyword  bool
	noMagnetFromHash bool
	preferTorrent    bool
}

func newRSSSource(meta SourceMeta, client *http.Client, spec SourceSpec, cfg rssKindConfig) Source {
	base := strings.TrimSpace(spec.URL)
	if base == "" {
		base = cfg.defaultURL
	}
	if base == "" {
		log.Printf("search: 来源 %s 缺少 URL，已忽略", meta.Name)
		return nil
	}
	param := cfg.keywordParam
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
	return &rssSource{
		meta:             meta,
		client:           client,
		baseURL:          base,
		keywordParam:     param,
		fullMode:         fullMode,
		filterByKeyword:  filter,
		noMagnetFromHash: cfg.noMagnetFromHash,
		preferTorrent:    cfg.preferTorrent,
	}
}

func (s *rssSource) Meta() SourceMeta { return s.meta }

func (s *rssSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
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
	items, err := parseFeedEntries(s.meta.Name, endpoint, body, s.noMagnetFromHash, s.preferTorrent)
	if err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	if s.filterByKeyword && kw != "" {
		items = filterItemsByKeyword(items, kw)
	}
	return items, nil
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

type rssItem struct {
	Title       string       `xml:"title"`
	Link        string       `xml:"link"`
	Description string       `xml:"description"`
	Encoded     string       `xml:"encoded"`
	Enclosure   rssEnclosure `xml:"enclosure"`
	PubDate     string       `xml:"pubDate"`
	InfoHash    string       `xml:"infoHash"`
	Size        string       `xml:"size"`
	// AniBT 扩展字段（encoding/xml 按 local name 匹配，命名空间无关）：
	FileSize string     `xml:"fileSize"` // <anibt:fileSize>，单位字节
	Torrent  rssTorrent `xml:"torrent"`  // <torrent xmlns="https://anibt.moe/xmlns/0.1/"> 嵌套种子元数据
}

// rssTorrent 承载部分索引站（AniBT）嵌套的种子元数据（真实 infohash / 字节大小）。
type rssTorrent struct {
	InfoHash      string `xml:"infohash"`
	ContentLength string `xml:"contentLength"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type atomEntry struct {
	Title     string     `xml:"title"`
	Links     []atomLink `xml:"link"`
	Summary   string     `xml:"summary"`
	Content   string     `xml:"content"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
}

type feedEnvelope struct {
	XMLName xml.Name
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	Entries []atomEntry `xml:"entry"`
}

type rawFeedEntry struct {
	title         string
	link          string
	enclosureURL  string
	enclosureType string
	enclosureLen  string
	pubDate       string
	infoHash      string
	size          string
	text          string
}

func parseFeedEntries(source, baseURL string, body []byte, noMagnetFromHash, preferTorrent bool) ([]Item, error) {
	var envelope feedEnvelope
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("RSS/Atom XML 解析失败: %w", err)
	}
	root := strings.ToLower(envelope.XMLName.Local)
	var raws []rawFeedEntry
	switch root {
	case "rss", "rdf":
		for _, it := range envelope.Channel.Items {
			raws = append(raws, rawFeedEntry{
				title:         it.Title,
				link:          it.Link,
				enclosureURL:  it.Enclosure.URL,
				enclosureType: it.Enclosure.Type,
				enclosureLen:  it.Enclosure.Length,
				pubDate:       strings.TrimSpace(it.PubDate),
				infoHash:      firstNonEmpty(strings.TrimSpace(it.InfoHash), strings.TrimSpace(it.Torrent.InfoHash)),
				size:          firstNonEmpty(strings.TrimSpace(it.Size), bytesFieldToSize(it.FileSize), bytesFieldToSize(it.Torrent.ContentLength)),
				text:          joinNonEmpty(" ", it.Description, it.Encoded),
			})
		}
	case "feed":
		for _, e := range envelope.Entries {
			raw := rawFeedEntry{
				title:   e.Title,
				pubDate: firstNonEmpty(strings.TrimSpace(e.Published), strings.TrimSpace(e.Updated)),
				text:    joinNonEmpty(" ", e.Summary, e.Content),
			}
			for _, l := range e.Links {
				href := strings.TrimSpace(l.Href)
				if href == "" {
					continue
				}
				typ := strings.ToLower(l.Type)
				isEnclosure := typ == "application/x-bittorrent" || strings.Contains(strings.ToLower(href), ".torrent") ||
					strings.HasPrefix(strings.ToLower(href), "magnet:")
				if isEnclosure && raw.enclosureURL == "" {
					raw.enclosureURL = href
					raw.enclosureType = l.Type
				}
				if raw.link == "" && (l.Rel == "" || l.Rel == "alternate") {
					raw.link = href
				}
			}
			if raw.link == "" && len(e.Links) > 0 {
				raw.link = e.Links[0].Href
			}
			raws = append(raws, raw)
		}
	default:
		return nil, fmt.Errorf("响应不是 RSS/Atom（根节点 %q）", envelope.XMLName.Local)
	}

	items := make([]Item, 0, len(raws))
	for _, raw := range raws {
		items = append(items, rawEntryToItem(source, baseURL, raw, noMagnetFromHash, preferTorrent))
	}
	return items, nil
}

var sizeInTextRe = regexp.MustCompile(`(?i)(?:文件大小|大小|尺寸|size)\s*[:：]?\s*([0-9]+(?:\.[0-9]+)?\s*[KMGT]i?B)`)

func rawEntryToItem(source, baseURL string, raw rawFeedEntry, noMagnetFromHash, preferTorrent bool) Item {
	title := collapseSpace(html.UnescapeString(raw.title))
	text := html.UnescapeString(raw.text)

	infoHash := ""
	if ih, ok := normalizeInfoHash(raw.infoHash); ok {
		infoHash = ih
	}
	if infoHash == "" {
		if ih, ok := extractInfohashFromMagnet(strings.TrimSpace(raw.enclosureURL)); ok {
			infoHash = ih
		}
	}
	if infoHash == "" {
		if ih, ok := extractInfohashFromMagnet(strings.TrimSpace(raw.link)); ok {
			infoHash = ih
		}
	}

	var candidates []string
	if u := strings.TrimSpace(raw.enclosureURL); u != "" {
		candidates = append(candidates, u)
	}
	if u := strings.TrimSpace(raw.link); u != "" {
		candidates = append(candidates, u)
	}
	// description 里可能藏磁力/种子/分享链接
	if text != "" {
		if link, _ := extractTargetLink(text); link != "" {
			candidates = append(candidates, link)
		}
	}

	var chosen string
	var cls linkClass
	for _, cand := range candidates {
		if strings.HasPrefix(strings.ToLower(cand), "magnet:") {
			ih, ok := extractInfohashFromMagnet(cand)
			if !ok {
				continue
			}
			if infoHash == "" {
				infoHash = ih
			}
			chosen = cand
			cls = linkClass{PanType: "magnet", Landing: LandingOffline, Valid: true}
			break
		}
		resolved := resolveRef(baseURL, cand)
		c := classifyRawURL(resolved)
		if !c.Valid {
			continue
		}
		if preferTorrent && c.PanType != "torrent" && c.PanType != "magnet" {
			continue
		}
		chosen = resolved
		cls = c
		break
	}

	if chosen == "" && infoHash != "" && !noMagnetFromHash {
		chosen = "magnet:?xt=urn:btih:" + infoHash
		cls = linkClass{PanType: "magnet", Landing: LandingOffline, Valid: true}
	}
	if chosen == "" {
		// 没有可识别的目标链接：保留标题让聚合器计入无效条目（不伪造链接）。
		return Item{
			Title:       title,
			PublishedAt: raw.pubDate,
			Size:        firstNonEmpty(raw.size, parseSizeFromText(text)),
			ExtractCode: cleanExtractCode(text),
		}
	}

	it := Item{
		Title:       title,
		ShareURL:    chosen,
		PanType:     cls.PanType,
		PublishedAt: raw.pubDate,
		Size:        raw.size,
		ExtractCode: firstNonEmpty(cleanExtractCode(text), cleanExtractCode(title)),
		InfoHash:    infoHash,
	}
	if it.Size == "" {
		it.Size = parseSizeFromText(text)
	}
	if it.Size == "" && raw.enclosureLen != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw.enclosureLen), 10, 64); err == nil && n > 0 {
			it.Size = formatBytes(n)
		}
	}
	if it.InfoHash == "" && strings.HasPrefix(strings.ToLower(it.ShareURL), "magnet:") {
		if ih, ok := extractInfohashFromMagnet(it.ShareURL); ok {
			it.InfoHash = ih
		}
	}
	return it
}

// bytesFieldToSize 把字节数字段（如 AniBT 的 anibt:fileSize / contentLength）转为可读大小。
func bytesFieldToSize(raw string) string {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return formatBytes(n)
}

func parseSizeFromText(text string) string {
	m := sizeInTextRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 4 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func joinNonEmpty(sep string, parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func firstNonEmpty(parts ...string) string {
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			return p
		}
	}
	return ""
}
