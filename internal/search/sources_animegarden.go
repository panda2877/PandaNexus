package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AnimeGarden 公开 API 来源适配器（BR-1.2）。
// 端点默认 https://api.animes.garden/resources，返回 JSON：
// {"status":"OK","resources":[{"title","href","magnet","size","createdAt",...}]}

const (
	animeGardenDefaultURL      = "https://api.animes.garden/resources"
	animeGardenDefaultPageSize = 20
)

type animeGardenSource struct {
	meta         SourceMeta
	client       *http.Client
	baseURL      string
	keywordParam string
	pageSize     int
}

func newAnimeGardenSource(meta SourceMeta, client *http.Client, spec SourceSpec) Source {
	// 2026-12-28 实测：api.animes.garden 在 Go 默认 HTTP/2 下会卡到超时，
	// 强制 HTTP/1.1 后 1s 内返回 200；仅在未注入自定义 Transport 时使用。
	if client == nil || client.Transport == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				ForceAttemptHTTP2:   false,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		}
	}
	base := strings.TrimSpace(spec.URL)
	if base == "" && spec.Options != nil {
		for _, key := range []string{"base_url", "endpoint", "api"} {
			if v := strings.TrimSpace(spec.Options[key]); v != "" {
				base = v
				break
			}
		}
	}
	if base == "" {
		base = animeGardenDefaultURL
	}
	if u, err := url.Parse(base); err != nil || u.Scheme == "" || u.Host == "" {
		log.Printf("search: animegarden 来源 %s URL 无效: %q", meta.Name, base)
		return nil
	}
	param := "search"
	pageSize := animeGardenDefaultPageSize
	if opts := spec.Options; opts != nil {
		if v := strings.TrimSpace(opts["keyword_param"]); v != "" {
			param = v
		}
		for _, key := range []string{"page_size", "pageSize"} {
			if v := strings.TrimSpace(opts[key]); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					pageSize = n
					break
				}
			}
		}
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return &animeGardenSource{
		meta:         meta,
		client:       client,
		baseURL:      base,
		keywordParam: param,
		pageSize:     pageSize,
	}
}

func (s *animeGardenSource) Meta() SourceMeta { return s.meta }

func (s *animeGardenSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
	kw := strings.TrimSpace(keyword)
	endpoint := s.baseURL
	if expanded, ok := expandKeywordPlaceholder(s.baseURL, kw); ok {
		endpoint = expanded
	} else {
		u, err := url.Parse(s.baseURL)
		if err != nil {
			return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
		}
		q := u.Query()
		if s.keywordParam != "" && kw != "" {
			q.Set(s.keywordParam, kw)
		}
		if q.Get("pageSize") == "" && s.pageSize > 0 {
			q.Set("pageSize", strconv.Itoa(s.pageSize))
		}
		u.RawQuery = q.Encode()
		endpoint = u.String()
	}
	body, err := httpGet(ctx, s.client, endpoint)
	if err != nil {
		return nil, err
	}
	items, err := parseAnimeGardenResponse(endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	return items, nil
}

type animeGardenResponse struct {
	Status    string                `json:"status"`
	Message   string                `json:"message"`
	Resources []animeGardenResource `json:"resources"`
}

type animeGardenResource struct {
	ID         int64             `json:"id"`
	Provider   string            `json:"provider"`
	ProviderID string            `json:"providerId"`
	Title      string            `json:"title"`
	Href       string            `json:"href"`
	Type       string            `json:"type"`
	Magnet     json.RawMessage   `json:"magnet"`
	Magnets    json.RawMessage   `json:"magnets"`
	Size       int64             `json:"size"`
	CreatedAt  string            `json:"createdAt"`
	FetchedAt  string            `json:"fetchedAt"`
	Fansub     *animeGardenParty `json:"fansub"`
	Publisher  *animeGardenParty `json:"publisher"`
}

type animeGardenParty struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// animeGardenMagnetList 兼容 magnet 为字符串或字符串数组、magnets 为数组两种形态。
func animeGardenMagnetList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if s := strings.TrimSpace(one); s != "" {
			return []string{s}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		out := make([]string, 0, len(many))
		for _, s := range many {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func parseAnimeGardenResponse(baseURL string, body []byte) ([]Item, error) {
	var resp animeGardenResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("AnimeGarden JSON 解析失败: %w", err)
	}
	if resp.Status != "" && !strings.EqualFold(strings.TrimSpace(resp.Status), "OK") {
		msg := strings.TrimSpace(resp.Message)
		if msg == "" {
			msg = "status=" + resp.Status
		}
		return nil, fmt.Errorf("AnimeGarden 返回状态 %q: %s", resp.Status, msg)
	}
	items := make([]Item, 0, len(resp.Resources))
	for _, r := range resp.Resources {
		items = append(items, animeGardenResourceToItem(baseURL, r))
	}
	return items, nil
}

func animeGardenResourceToItem(baseURL string, r animeGardenResource) Item {
	title := collapseSpace(strings.TrimSpace(r.Title))
	publishedAt := firstNonEmpty(strings.TrimSpace(r.CreatedAt), strings.TrimSpace(r.FetchedAt))
	size := ""
	if r.Size > 0 {
		size = formatBytes(r.Size)
	}

	candidates := make([]string, 0, 4)
	candidates = append(candidates, animeGardenMagnetList(r.Magnet)...)
	candidates = append(candidates, animeGardenMagnetList(r.Magnets)...)
	if href := strings.TrimSpace(r.Href); href != "" {
		candidates = append(candidates, href)
	}

	infoHash := ""
	chosen := ""
	var cls linkClass
	for _, cand := range candidates {
		if strings.HasPrefix(strings.ToLower(cand), "magnet:") {
			ih, ok := extractInfohashFromMagnet(cand)
			if !ok {
				continue
			}
			chosen = cand
			infoHash = ih
			cls = linkClass{PanType: "magnet", Landing: LandingOffline, Valid: true}
			break
		}
		resolved := resolveRef(baseURL, cand)
		c := classifyRawURL(resolved)
		if !c.Valid {
			continue
		}
		chosen = resolved
		cls = c
		break
	}

	if chosen == "" {
		// 没有可落地链接：保留标题/时间/大小，由聚合器计入无效条目。
		return Item{
			Title:       title,
			PublishedAt: publishedAt,
			Size:        size,
		}
	}

	it := Item{
		Title:       title,
		ShareURL:    chosen,
		PanType:     cls.PanType,
		Landing:     cls.Landing,
		PublishedAt: publishedAt,
		Size:        size,
		InfoHash:    infoHash,
	}
	if it.InfoHash == "" && strings.HasPrefix(strings.ToLower(it.ShareURL), "magnet:") {
		if ih, ok := extractInfohashFromMagnet(it.ShareURL); ok {
			it.InfoHash = ih
		}
	}
	return it
}
