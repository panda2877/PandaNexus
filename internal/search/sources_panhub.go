package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PanHub 公开插件站点适配器（BR-1 资源发现）。
// 对应 PanHub（wu529778790/panhub.shenzjd.com，MIT）中的网盘搜盘来源：
//   - melost（melost.cn，影盘社）：POST /v1/search/disk，JSON 响应，data.list[].link
//   - quark4k（quark4k.com）：Flarum GET /api/discussions，JSON:API 响应，正文在 included posts.contentHtml
//   - dyyjv（dyyjv.com，电影云集）：WordPress 两段式，GET /wp-json/wp/v2/search 取 id，再抓 /<id>.html 详情页
//   - pansearch（pansearch.me）：Next.js 两段式，先取检索页 buildId，再请求 /_next/data/<buildId>/search.json
//     （2026-12-28 本机直连 DNS 失败/超时，适配器已实现但默认停用，保留在清单中）
//   - ouge / wanou（woog.nxog.eu.org）：苹果 CMS JSON GET /api.php/provide/vod?ac=detail&wd=<kw>，
//     vod_down_from / vod_down_url 以 $$$ 成对给出网盘类型与链接（两者实测同一上游，默认启用）
//
// 来源配置走 SourceSpec：
//   - Kind 可为 panhub（配合 Options["site"]=melost|quark4k|dyyjv|pansearch|ouge|wanou）
//     或直接 melost/quark4k/dyyjv/pansearch/ouge/wanou；
//   - URL 覆盖站点 base（默认分别 https://www.melost.cn / https://quark4k.com / https://dyyjv.com /
//     https://www.pansearch.me / https://woog.nxog.eu.org）；
//   - Options["api_path"]（别名 search_path）覆盖检索接口路径；
//   - pansearch 额外支持 Options["page_path"]（检索页路径，默认 /search）、
//     Options["data_path"]（JSON API 路径，支持 {build_id} 占位）、Options["build_id"]（跳过 HTML 取 buildId）；
//   - Options["detail_path"] 覆盖 dyyjv 详情页模板（默认 /{id}.html）；
//   - Options["pages"] melost / pansearch 最大翻页数（默认 1）；
//   - Options["max_details"] dyyjv 最多抓取的详情页数（默认 5）。

const (
	panHubSiteMelost    = "melost"
	panHubSiteQuark4k   = "quark4k"
	panHubSiteDyyjv     = "dyyjv"
	panHubSitePansearch = "pansearch"
	panHubSiteOuge      = "ouge"
	panHubSiteWanou     = "wanou"

	panHubDefaultMelostBase    = "https://www.melost.cn"
	panHubDefaultQuark4kBase   = "https://quark4k.com"
	panHubDefaultDyyjvBase     = "https://dyyjv.com"
	panHubDefaultPansearchBase = "https://www.pansearch.me"
	panHubDefaultNxogBase      = "https://woog.nxog.eu.org"

	panHubMelostPath    = "/v1/search/disk"
	panHubQuark4kPath   = "/api/discussions"
	panHubDyyjvPath     = "/wp-json/wp/v2/search"
	panHubPansearchPath = "/search"
	panHubNxogPath      = "/api.php/provide/vod"

	panHubBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	panHubMaxBody   = 8 << 20
)

type panHubSource struct {
	meta              SourceMeta
	client            *http.Client
	site              string
	baseURL           string
	searchPath        string
	detailPath        string
	buildID           string
	dataPath          string
	pages             int
	maxDetails        int
	detailConcurrency int
}

// newPanHubSource 按配置构造 PanHub 站点适配器；无法确定站点或 base URL 非法时返回 nil（与其他适配器一致）。
func newPanHubSource(meta SourceMeta, client *http.Client, spec SourceSpec, kindHint string) Source {
	if client == nil {
		client = defaultHTTPClient()
	}
	opts := spec.Options

	site := ""
	if opts != nil {
		site = strings.ToLower(strings.TrimSpace(opts["site"]))
	}
	if site == "" {
		switch strings.ToLower(strings.TrimSpace(kindHint)) {
		case panHubSiteMelost, panHubSiteQuark4k, panHubSiteDyyjv,
			panHubSitePansearch, panHubSiteOuge, panHubSiteWanou:
			site = strings.ToLower(strings.TrimSpace(kindHint))
		}
	}
	if site == "" {
		site = inferPanHubSite(spec.Name, spec.URL)
	}
	if site == "" {
		log.Printf("search: panhub 来源 %s 未配置 site（melost/quark4k/dyyjv/pansearch/ouge/wanou），已忽略", meta.Name)
		return nil
	}

	var defaultBase, defaultPath string
	switch site {
	case panHubSiteMelost:
		defaultBase, defaultPath = panHubDefaultMelostBase, panHubMelostPath
	case panHubSiteQuark4k:
		defaultBase, defaultPath = panHubDefaultQuark4kBase, panHubQuark4kPath
	case panHubSiteDyyjv:
		defaultBase, defaultPath = panHubDefaultDyyjvBase, panHubDyyjvPath
	case panHubSitePansearch:
		defaultBase, defaultPath = panHubDefaultPansearchBase, panHubPansearchPath
	case panHubSiteOuge, panHubSiteWanou:
		defaultBase, defaultPath = panHubDefaultNxogBase, panHubNxogPath
	default:
		log.Printf("search: panhub 来源 %s 的 site=%q 不受支持，已忽略", meta.Name, site)
		return nil
	}

	base := strings.TrimSpace(spec.URL)
	if base == "" {
		base = defaultBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		log.Printf("search: panhub 来源 %s URL 无效: %q", meta.Name, base)
		return nil
	}
	base = strings.TrimRight(base, "/")

	searchPath := defaultPath
	dataPath := ""
	buildID := ""
	if opts != nil {
		if site == panHubSitePansearch {
			if v := strings.TrimSpace(opts["page_path"]); v != "" {
				searchPath = v
			} else if v := strings.TrimSpace(opts["search_path"]); v != "" {
				searchPath = v
			}
			if v := strings.TrimSpace(opts["data_path"]); v != "" {
				dataPath = v
			} else if v := strings.TrimSpace(opts["api_path"]); v != "" {
				dataPath = v
			}
			buildID = strings.TrimSpace(opts["build_id"])
		} else {
			if v := strings.TrimSpace(opts["api_path"]); v != "" {
				searchPath = v
			} else if v := strings.TrimSpace(opts["search_path"]); v != "" {
				searchPath = v
			}
		}
	}

	detailPath := "/{id}.html"
	if opts != nil {
		if v := strings.TrimSpace(opts["detail_path"]); v != "" {
			detailPath = v
		}
	}

	pages := 1
	if opts != nil {
		if v := strings.TrimSpace(opts["pages"]); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				pages = n
			}
		}
	}
	if pages > 10 {
		pages = 10
	}

	maxDetails := 5
	if opts != nil {
		if v := strings.TrimSpace(opts["max_details"]); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				maxDetails = n
			}
		}
	}

	return &panHubSource{
		meta:              meta,
		client:            client,
		site:              site,
		baseURL:           base,
		searchPath:        searchPath,
		detailPath:        detailPath,
		buildID:           buildID,
		dataPath:          dataPath,
		pages:             pages,
		maxDetails:        maxDetails,
		detailConcurrency: 3,
	}
}

// InferPanHubSite 导出推断站点（供采纳上游提示时把插件名/URL 映射到内置 PanHub 站点适配器）。
// 已知站点：melost | quark4k | dyyjv | pansearch | ouge | wanou；无法匹配返回空串。
func InferPanHubSite(name, rawURL string) string {
	return inferPanHubSite(name, rawURL)
}

func inferPanHubSite(name, rawURL string) string {
	hay := strings.ToLower(strings.TrimSpace(name) + " " + strings.TrimSpace(rawURL))
	switch {
	case strings.Contains(hay, "melost"):
		return panHubSiteMelost
	case strings.Contains(hay, "quark4k"):
		return panHubSiteQuark4k
	case strings.Contains(hay, "dyyjv") || strings.Contains(hay, "dyyjpro"):
		return panHubSiteDyyjv
	case strings.Contains(hay, "pansearch"):
		return panHubSitePansearch
	case strings.Contains(hay, "ouge"):
		return panHubSiteOuge
	case strings.Contains(hay, "wanou"):
		return panHubSiteWanou
	default:
		return ""
	}
}

func (s *panHubSource) Meta() SourceMeta { return s.meta }

func (s *panHubSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
	kw := strings.TrimSpace(keyword)
	switch s.site {
	case panHubSiteMelost:
		return s.fetchMelost(ctx, kw)
	case panHubSiteQuark4k:
		return s.fetchQuark4k(ctx, kw)
	case panHubSiteDyyjv:
		return s.fetchDyyjv(ctx, kw)
	case panHubSitePansearch:
		return s.fetchPansearch(ctx, kw)
	case panHubSiteOuge, panHubSiteWanou:
		return s.fetchNxog(ctx, kw)
	default:
		return nil, fmt.Errorf("search: 来源 %s 站点 %q 不受支持", s.meta.Name, s.site)
	}
}

func panHubJoinURL(base, path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if path == "" {
		return base
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}

func (s *panHubSource) origin() string {
	u, err := url.Parse(s.baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return s.baseURL
	}
	return u.Scheme + "://" + u.Host
}

func panHubRequest(ctx context.Context, client *http.Client, method, endpoint string, body []byte, headers map[string]string) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return nil, fmt.Errorf("search: 构造请求 %s: %w", endpoint, err)
	}
	req.Header.Set("User-Agent", panHubBrowserUA)
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, panHubMaxBody))
	if err != nil {
		return nil, fmt.Errorf("search: 读取 %s: %w", endpoint, err)
	}
	return data, nil
}

// ---------- melost（影盘社） ----------

// panHubFlexString 兼容站点把 size 等字段返回成数字或字符串（melost 实测 size 为 int）。
type panHubFlexString string

func (f *panHubFlexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if s[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = panHubFlexString(v)
		return nil
	}
	*f = panHubFlexString(s)
	return nil
}

type melostItem struct {
	DiskID     string           `json:"disk_id"`
	DiskName   string           `json:"disk_name"`
	DiskPass   string           `json:"disk_pass"`
	DiskType   string           `json:"disk_type"`
	SharedTime string           `json:"shared_time"`
	Link       string           `json:"link"`
	Size       panHubFlexString `json:"size"`
}

type melostResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data *struct {
		List  []melostItem `json:"list"`
		Total int          `json:"total"`
	} `json:"data"`
}

func (s *panHubSource) fetchMelost(ctx context.Context, keyword string) ([]Item, error) {
	endpoint := panHubJoinURL(s.baseURL, s.searchPath)
	items := make([]Item, 0)
	seen := map[string]bool{}
	for page := 1; page <= s.pages; page++ {
		reqBody := map[string]any{
			"page":          page,
			"q":             keyword,
			"user":          "",
			"exact":         false,
			"user_distinct": false,
			"format":        []string{},
			"share_time":    "",
			"share_year":    "",
			"size":          30,
			"order":         "",
			"type":          "",
			"search_ticket": "",
			"exclude_user":  []string{},
			"adv_params": map[string]any{
				"wechat_pwd":  "",
				"search_code": "",
				"platform":    "pc",
				"fp_data":     "",
				"automated":   "0",
			},
		}
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
		}
		headers := map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
			"Origin":       s.origin(),
			"Referer":      s.origin() + "/search",
		}
		body, err := panHubRequest(ctx, s.client, http.MethodPost, endpoint, payload, headers)
		if err != nil {
			return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
		}
		var resp melostResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
		}
		if resp.Code != 0 && resp.Code != 200 {
			return nil, fmt.Errorf("search: 来源 %s 返回业务错误 code=%d msg=%s", s.meta.Name, resp.Code, strings.TrimSpace(resp.Msg))
		}
		if resp.Data == nil || len(resp.Data.List) == 0 {
			break
		}
		for _, it := range resp.Data.List {
			title := cleanPanHubText(it.DiskName)
			if title == "" {
				title = keyword
			}
			size := strings.TrimSpace(string(it.Size))
			if size == "0" {
				size = ""
			}
			item, ok := panHubItemFromLink(title, it.Link, it.DiskPass, strings.TrimSpace(it.SharedTime), size, seen)
			if !ok {
				continue
			}
			items = append(items, item)
		}
		if len(resp.Data.List) < 30 {
			break
		}
	}
	return items, nil
}

// ---------- quark4k（Flarum） ----------

type quark4kDiscussion struct {
	ID         string `json:"id"`
	Attributes struct {
		Title       string `json:"title"`
		CreatedAt   string `json:"createdAt"`
		ContentHTML string `json:"contentHtml"`
	} `json:"attributes"`
	Relationships struct {
		MostRelevantPost struct {
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"mostRelevantPost"`
		FirstPost struct {
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"firstPost"`
		LastPost struct {
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"lastPost"`
	} `json:"relationships"`
}

type quark4kIncluded struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		ContentHTML string `json:"contentHtml"`
	} `json:"attributes"`
}

type quark4kResponse struct {
	Data     []quark4kDiscussion `json:"data"`
	Included []quark4kIncluded   `json:"included"`
}

func (s *panHubSource) fetchQuark4k(ctx context.Context, keyword string) ([]Item, error) {
	endpoint := panHubJoinURL(s.baseURL, s.searchPath)
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	endpoint += sep +
		"include=user%2ClastPostedUser%2CmostRelevantPost%2CmostRelevantPost.user%2Ctags%2Ctags.parent%2CfirstPost" +
		"&filter[q]=" + url.QueryEscape(keyword) +
		"&sort&page[offset]=0&page[limit]=50"

	headers := map[string]string{
		"Accept":  "application/json, text/plain, */*",
		"Referer": s.origin() + "/",
	}
	body, err := panHubRequest(ctx, s.client, http.MethodGet, endpoint, nil, headers)
	if err != nil {
		return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
	}
	var resp quark4kResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	if len(resp.Data) == 0 {
		return []Item{}, nil
	}

	posts := make(map[string]string, len(resp.Included))
	for _, inc := range resp.Included {
		if inc.ID != "" && strings.TrimSpace(inc.Attributes.ContentHTML) != "" {
			posts[inc.ID] = inc.Attributes.ContentHTML
		}
	}

	items := make([]Item, 0)
	seen := map[string]bool{}
	kwLower := strings.ToLower(keyword)
	for _, disc := range resp.Data {
		title := cleanPanHubText(disc.Attributes.Title)
		// 与 PanHub 插件保持一致：标题明确存在但不含关键词的条目跳过。
		if kwLower != "" && title != "" && !strings.Contains(strings.ToLower(title), kwLower) {
			continue
		}
		if title == "" {
			title = keyword
		}

		postID := ""
		switch {
		case disc.Relationships.MostRelevantPost.Data != nil && disc.Relationships.MostRelevantPost.Data.ID != "":
			postID = disc.Relationships.MostRelevantPost.Data.ID
		case disc.Relationships.FirstPost.Data != nil && disc.Relationships.FirstPost.Data.ID != "":
			postID = disc.Relationships.FirstPost.Data.ID
		case disc.Relationships.LastPost.Data != nil && disc.Relationships.LastPost.Data.ID != "":
			postID = disc.Relationships.LastPost.Data.ID
		default:
			postID = disc.ID
		}
		content := posts[postID]
		if content == "" {
			content = posts[disc.ID]
		}
		if content == "" {
			content = disc.Attributes.ContentHTML
		}
		if strings.TrimSpace(content) == "" {
			continue
		}

		refs := extractPanHubLinkRefs(content, s.origin()+"/")
		publishedAt := strings.TrimSpace(disc.Attributes.CreatedAt)
		for _, ref := range refs {
			item, ok := panHubItemFromLink(title, ref.URL, ref.Code, publishedAt, "", seen)
			if !ok {
				continue
			}
			items = append(items, item)
		}
	}
	return items, nil
}

// ---------- dyyjv（电影云集，WordPress 两段式） ----------

type dyyjvSearchItem struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

type dyyjvResult struct {
	entry dyyjvSearchItem
	refs  []panHubLinkRef
	err   error
}

func (s *panHubSource) fetchDyyjv(ctx context.Context, keyword string) ([]Item, error) {
	searchEndpoint := panHubJoinURL(s.baseURL, s.searchPath)
	u, err := url.Parse(searchEndpoint)
	if err != nil {
		return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
	}
	q := u.Query()
	q.Set("search", keyword)
	q.Set("per_page", "10")
	u.RawQuery = q.Encode()

	headers := map[string]string{"Accept": "application/json"}
	body, err := panHubRequest(ctx, s.client, http.MethodGet, u.String(), nil, headers)
	if err != nil {
		return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
	}
	var found []dyyjvSearchItem
	if err := json.Unmarshal(body, &found); err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	if len(found) == 0 {
		return []Item{}, nil
	}
	if len(found) > s.maxDetails {
		found = found[:s.maxDetails]
	}

	results := make([]dyyjvResult, len(found))
	sem := make(chan struct{}, s.detailConcurrency)
	var wg sync.WaitGroup
	for i := range found {
		wg.Add(1)
		go func(idx int, entry dyyjvSearchItem) {
			defer wg.Done()
			results[idx].entry = entry
			if entry.ID <= 0 {
				results[idx].err = fmt.Errorf("无效的条目 id=%d", entry.ID)
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx].err = ctx.Err()
				return
			}
			path := strings.ReplaceAll(s.detailPath, "{id}", strconv.Itoa(entry.ID))
			detailURL := panHubJoinURL(s.baseURL, path)
			page, err := panHubRequest(ctx, s.client, http.MethodGet, detailURL, nil, nil)
			if err != nil {
				results[idx].err = err
				return
			}
			results[idx].refs = extractPanHubLinkRefs(string(page), detailURL)
		}(i, found[i])
	}
	wg.Wait()

	items := make([]Item, 0)
	seen := map[string]bool{}
	failed := 0
	var firstErr error
	for _, res := range results {
		if res.err != nil {
			failed++
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		title := cleanPanHubText(res.entry.Title)
		if title == "" {
			title = keyword
		}
		for _, ref := range res.refs {
			item, ok := panHubItemFromLink(title, ref.URL, ref.Code, "", "", seen)
			if !ok {
				continue
			}
			items = append(items, item)
		}
	}
	if failed == len(results) && len(results) > 0 {
		return nil, fmt.Errorf("search: 来源 %s 详情页全部抓取失败（%d/%d）: %w", s.meta.Name, failed, len(results), firstErr)
	}
	if len(items) == 0 && failed > 0 {
		return nil, fmt.Errorf("search: 来源 %s 有 %d/%d 个详情页抓取失败且未解析到链接: %w", s.meta.Name, failed, len(results), firstErr)
	}
	return items, nil
}

// ---------- pansearch（Next.js 两段式） ----------

type panSearchResponse struct {
	PageProps struct {
		Data *struct {
			Total int             `json:"total"`
			Data  []panSearchItem `json:"data"`
		} `json:"data"`
	} `json:"pageProps"`
}

type panSearchItem struct {
	ID      json.RawMessage `json:"id"`
	Content string          `json:"content"`
	Pan     string          `json:"pan"`
	Image   string          `json:"image"`
	Time    string          `json:"time"`
}

var (
	panSearchBuildIDRe   = regexp.MustCompile(`"buildId"\s*:\s*"([^"]+)"`)
	panSearchNextDataRe  = regexp.MustCompile(`(?s)<script[^>]+id="__NEXT_DATA__"[^>]*>(.*?)</script>`)
	panSearchLineBreakRe = regexp.MustCompile(`(?i)<br\s*/?>|</p\s*>|</div\s*>|\n`)
)

func extractPanSearchBuildID(page []byte) string {
	if m := panSearchBuildIDRe.FindSubmatch(page); len(m) > 1 {
		return strings.TrimSpace(string(m[1]))
	}
	if m := panSearchNextDataRe.FindSubmatch(page); len(m) > 1 {
		var meta struct {
			BuildID string `json:"buildId"`
		}
		if err := json.Unmarshal(m[1], &meta); err == nil {
			return strings.TrimSpace(meta.BuildID)
		}
	}
	return ""
}

func panSearchTitleFromContent(content, keyword string) string {
	text := html.UnescapeString(panSearchLineBreakRe.ReplaceAllString(content, "\n"))
	for _, prefix := range []string{"名称：", "名称:"} {
		idx := strings.Index(text, prefix)
		if idx < 0 {
			continue
		}
		rest := text[idx+len(prefix):]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[:nl]
		}
		if title := cleanPanHubText(strings.TrimSpace(rest)); title != "" {
			return title
		}
	}
	return keyword
}

func (s *panHubSource) fetchPansearch(ctx context.Context, keyword string) ([]Item, error) {
	buildID := s.buildID
	if buildID == "" && (s.dataPath == "" || strings.Contains(s.dataPath, "{build_id}")) {
		pageURL := panHubJoinURL(s.baseURL, s.searchPath)
		page, err := panHubRequest(ctx, s.client, http.MethodGet, pageURL, nil, map[string]string{
			"Accept":  "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
			"Referer": s.origin() + "/",
		})
		if err != nil {
			return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
		}
		buildID = extractPanSearchBuildID(page)
		if buildID == "" {
			return nil, fmt.Errorf("search: 来源 %s 未能从检索页提取 buildId", s.meta.Name)
		}
	}

	const pageSize = 10
	items := make([]Item, 0)
	seen := map[string]bool{}
	for page := 1; page <= s.pages; page++ {
		offset := (page - 1) * pageSize
		var endpoint string
		if s.dataPath != "" {
			path := strings.ReplaceAll(s.dataPath, "{build_id}", url.PathEscape(buildID))
			endpoint = panHubJoinURL(s.baseURL, path)
		} else {
			pageRoute := strings.TrimLeft(strings.TrimSpace(s.searchPath), "/")
			endpoint = s.origin() + "/_next/data/" + url.PathEscape(buildID) + "/" + pageRoute + ".json"
		}
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
		}
		q := u.Query()
		q.Set("keyword", keyword)
		q.Set("offset", strconv.Itoa(offset))
		u.RawQuery = q.Encode()

		body, err := panHubRequest(ctx, s.client, http.MethodGet, u.String(), nil, map[string]string{
			"Accept":  "application/json, text/plain, */*",
			"Referer": s.origin() + "/",
		})
		if err != nil {
			return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
		}
		var resp panSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
		}
		if resp.PageProps.Data == nil || len(resp.PageProps.Data.Data) == 0 {
			break
		}
		for _, it := range resp.PageProps.Data.Data {
			title := panSearchTitleFromContent(it.Content, keyword)
			refs := extractPanHubLinkRefs(it.Content, s.origin()+"/")
			for _, ref := range refs {
				item, ok := panHubItemFromLink(title, ref.URL, ref.Code, strings.TrimSpace(it.Time), "", seen)
				if !ok {
					continue
				}
				items = append(items, item)
			}
		}
		if len(resp.PageProps.Data.Data) < pageSize {
			break
		}
		if resp.PageProps.Data.Total > 0 && offset+len(resp.PageProps.Data.Data) >= resp.PageProps.Data.Total {
			break
		}
	}
	return items, nil
}

// ---------- ouge / wanou（苹果 CMS JSON，同一上游） ----------

type nxogResponse struct {
	Code      int        `json:"code"`
	Msg       string     `json:"msg"`
	Page      int        `json:"page"`
	PageCount int        `json:"pagecount"`
	Limit     int        `json:"limit"`
	Total     int        `json:"total"`
	List      []nxogItem `json:"list"`
}

type nxogItem struct {
	VodID       json.RawMessage `json:"vod_id"`
	VodName     string          `json:"vod_name"`
	VodDownFrom string          `json:"vod_down_from"`
	VodDownURL  string          `json:"vod_down_url"`
	VodPubdate  string          `json:"vod_pubdate"`
	VodTime     string          `json:"vod_time"`
	VodRemarks  string          `json:"vod_remarks"`
	VodYear     string          `json:"vod_year"`
}

func (s *panHubSource) fetchNxog(ctx context.Context, keyword string) ([]Item, error) {
	endpoint := panHubJoinURL(s.baseURL, s.searchPath)
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("search: 构造来源 %s 请求: %w", s.meta.Name, err)
	}
	q := u.Query()
	q.Set("ac", "detail")
	q.Set("wd", keyword)
	u.RawQuery = q.Encode()

	body, err := panHubRequest(ctx, s.client, http.MethodGet, u.String(), nil, map[string]string{
		"Accept":  "application/json, text/plain, */*",
		"Referer": s.origin() + "/",
	})
	if err != nil {
		return nil, fmt.Errorf("search: 来源 %s: %w", s.meta.Name, err)
	}
	var resp nxogResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("search: 解析来源 %s: %w", s.meta.Name, err)
	}
	if resp.Code != 1 {
		return nil, fmt.Errorf("search: 来源 %s 返回业务错误 code=%d msg=%s", s.meta.Name, resp.Code, strings.TrimSpace(resp.Msg))
	}
	if len(resp.List) == 0 {
		return []Item{}, nil
	}

	items := make([]Item, 0)
	seen := map[string]bool{}
	for _, it := range resp.List {
		title := cleanPanHubText(strings.TrimSpace(it.VodName))
		if title == "" {
			continue
		}
		fromParts := strings.Split(it.VodDownFrom, "$$$")
		urlParts := strings.Split(it.VodDownURL, "$$$")
		n := len(fromParts)
		if len(urlParts) < n {
			n = len(urlParts)
		}
		if n == 0 {
			continue
		}
		publishedAt := firstNonEmpty(strings.TrimSpace(it.VodPubdate), strings.TrimSpace(it.VodTime))
		for i := 0; i < n; i++ {
			rawURL := strings.TrimSpace(urlParts[i])
			if rawURL == "" {
				continue
			}
			item, ok := panHubItemFromLink(title, rawURL, "", publishedAt, "", seen)
			if !ok {
				continue
			}
			items = append(items, item)
		}
	}
	return items, nil
}

// ---------- 公共解析辅助 ----------

type panHubLinkRef struct {
	URL  string
	Code string
}

func cleanPanHubText(s string) string {
	return stripHTML(s)
}

func panHubLinkKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

var panHubBlockBoundaryRe = regexp.MustCompile(`(?is)<br\s*/?>|</p\s*>|</div\s*>|</li\s*>|\n|<p(?:\s[^>]*)?>|<div(?:\s[^>]*)?>`)

// panHubCodeNear 在链接所在区块及相邻区块寻找「提取码/密码」，避免整页窗口把别的链接提取码串过来。
func panHubCodeNear(text string, start, end int) string {
	bounds := panHubBlockBoundaryRe.FindAllStringIndex(text, -1)
	segs := make([][2]int, 0, len(bounds)+1)
	segStart := 0
	for _, b := range bounds {
		if b[0] > segStart {
			segs = append(segs, [2]int{segStart, b[0]})
		}
		segStart = b[1]
	}
	if segStart < len(text) {
		segs = append(segs, [2]int{segStart, len(text)})
	}
	if len(segs) == 0 {
		return ""
	}
	idx := 0
	for i, s := range segs {
		if start >= s[0] && start <= s[1] {
			idx = i
			break
		}
		if s[0] > start {
			if i > 0 {
				idx = i - 1
			}
			break
		}
		idx = i
	}
	clean := func(a, b int) string {
		if a < 0 {
			a = 0
		}
		if b > len(text) {
			b = len(text)
		}
		if a >= b {
			return ""
		}
		return html.UnescapeString(htmlTagRe.ReplaceAllString(text[a:b], " "))
	}
	for _, j := range []int{idx, idx - 1, idx + 1} {
		if j < 0 || j >= len(segs) {
			continue
		}
		rawSeg := text[segs[j][0]:segs[j][1]]
		// 相邻区块若本身含别的链接，不借用其提取码，避免把别的网盘链接的提取码串过来。
		if j != idx && (strings.Contains(rawSeg, "http://") || strings.Contains(rawSeg, "https://") || strings.Contains(strings.ToLower(rawSeg), "<a ") || strings.Contains(strings.ToLower(rawSeg), "<a\t")) {
			continue
		}
		if code := cleanExtractCode(clean(segs[j][0], segs[j][1])); code != "" {
			return code
		}
	}
	return ""
}

// extractPanHubLinkRefs 从 HTML 片段提取可识别的网盘分享链接与附近提取码。
// 优先解析 <a href>，再补充纯文本 URL（跳过被省略号截断的展示文本）。
func extractPanHubLinkRefs(page, baseURL string) []panHubLinkRef {
	seen := map[string]bool{}
	refs := make([]panHubLinkRef, 0)
	add := func(raw, code string) {
		raw = trimLinkPunct(html.UnescapeString(strings.TrimSpace(raw)))
		if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(strings.ToLower(raw), "javascript:") {
			return
		}
		if !strings.HasPrefix(strings.ToLower(raw), "http://") &&
			!strings.HasPrefix(strings.ToLower(raw), "https://") &&
			!strings.HasPrefix(strings.ToLower(raw), "magnet:") {
			raw = resolveRef(baseURL, raw)
		}
		if !classifyRawURL(raw).Valid {
			return
		}
		key := panHubLinkKey(raw)
		if seen[key] {
			return
		}
		seen[key] = true
		if code == "" {
			code = firstNonEmpty(extractCodeFromURL(raw), cleanExtractCode(raw))
		}
		refs = append(refs, panHubLinkRef{URL: raw, Code: normalizeCode(code)})
	}

	for _, loc := range htmlAnchorRe.FindAllStringSubmatchIndex(page, -1) {
		if len(loc) < 4 {
			continue
		}
		href := page[loc[2]:loc[3]]
		add(href, panHubCodeNear(page, loc[0], loc[1]))
	}

	cleaned := html.UnescapeString(htmlTagRe.ReplaceAllString(page, " "))
	for _, loc := range urlInTextRe.FindAllStringIndex(cleaned, -1) {
		if len(loc) < 2 {
			continue
		}
		candidate := cleaned[loc[0]:loc[1]]
		if strings.HasSuffix(candidate, "...") || strings.HasSuffix(candidate, "…") {
			continue
		}
		code := panHubCodeNear(cleaned, loc[0], loc[1])
		add(candidate, code)
	}
	return refs
}

// panHubItemFromLink 把候选链接转成 Item：仅保留可识别网盘分享链接，并按站点内链接去重。
func panHubItemFromLink(title, rawURL, code, publishedAt, size string, seen map[string]bool) (Item, bool) {
	raw := trimLinkPunct(strings.TrimSpace(html.UnescapeString(rawURL)))
	if raw == "" {
		return Item{}, false
	}
	cls := classifyRawURL(raw)
	if !cls.Valid {
		return Item{}, false
	}
	key := panHubLinkKey(raw)
	if seen[key] {
		return Item{}, false
	}
	seen[key] = true
	if code == "" {
		code = firstNonEmpty(extractCodeFromURL(raw), cleanExtractCode(raw))
	}
	cleanTitle := cleanPanHubText(title)
	it := Item{
		Title:       cleanTitle,
		ShareURL:    raw,
		PanType:     cls.PanType,
		Quality:     QualityFromTitle(cleanTitle),
		IsQuark:     cls.PanType == "quark",
		Landing:     cls.Landing,
		ExtractCode: normalizeCode(code),
		PublishedAt: strings.TrimSpace(publishedAt),
		Size:        strings.TrimSpace(size),
	}
	if it.PublishedAt != "" {
		// 保留来源给出的时间文本，仅做常见格式归一（YYYY-MM-DD HH:MM:SS -> RFC3339 本地格式）。
		if t, err := time.Parse("2006-01-02 15:04:05", it.PublishedAt); err == nil {
			it.PublishedAt = t.Format("2006-01-02T15:04:05")
		}
	}
	return it, true
}
