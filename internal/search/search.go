// Package search 实现 BR-1 资源发现：来源适配器契约、聚合器（独立超时 + 缓存 + 失效判定）、
// 已在库标记、手动粘贴链接解析、上游来源变更提示。
package search

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/store"
)

// Item 是归一化后的资源条目（BR-1 §2）。
type Item struct {
	Title       string `json:"title"`
	ShareURL    string `json:"share_url"`
	PanType     string `json:"pan_type"` // 115 | quark | others
	Quality     string `json:"quality"`  // 4K | 2160p | 1080p | 720p | 未知
	IsQuark     bool   `json:"is_quark"`
	Source      string `json:"source"`
	PublishedAt string `json:"published_at,omitempty"`
	InLibrary   bool   `json:"in_library"`
}

// SourceMeta 是来源的元数据（BR-1 §1）。
type SourceMeta struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // tg-channel | site
	Priority int    `json:"priority"`
	Tags     string `json:"tags"`
	Enabled  bool   `json:"enabled"`
}

// Source 是来源适配器契约（BR-1 §2）：fetch(keyword) → Item[]，失败返回 error，由聚合器记录状态。
type Source interface {
	Meta() SourceMeta
	Fetch(ctx context.Context, keyword string) ([]Item, error)
}

// ---------- 归一化 ----------

var qualityPatterns = []struct {
	re  *regexp.Regexp
	out string
}{
	{regexp.MustCompile(`(?i)\b(4k|2160p)\b`), "4K"},
	{regexp.MustCompile(`(?i)\b1080p\b`), "1080p"},
	{regexp.MustCompile(`(?i)\b720p\b`), "720p"},
}

// QualityFromTitle 从标题解析画质（BR-1 §2）。
func QualityFromTitle(title string) string {
	for _, p := range qualityPatterns {
		if p.re.MatchString(title) {
			return p.out
		}
	}
	return "未知"
}

// PanTypeFromURL 由链接域名判定网盘类型（BR-1 §2）。
func PanTypeFromURL(raw string) (panType string, isQuark bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "others", false
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "pan.quark.cn" || strings.HasSuffix(host, ".quark.cn"):
		return "quark", true
	case host == "115.com" || strings.HasSuffix(host, ".115.com") ||
		strings.HasSuffix(host, ".115cdn.com") || strings.Contains(host, "115"):
		return "115", false
	case host == "pan.baidu.com" || strings.HasSuffix(host, ".baidu.com") ||
		host == "aliyundrive.com" || strings.HasSuffix(host, ".aliyundrive.com") ||
		host == "alipan.com":
		return "others", false
	default:
		return "others", false
	}
}

// Normalize 归一化条目：补 Source / PanType / IsQuark / Quality。
func Normalize(source string, items []Item) []Item {
	out := make([]Item, 0, len(items))
	for _, it := range items {
		it.Source = source
		it.Title = strings.TrimSpace(it.Title)
		it.ShareURL = strings.TrimSpace(it.ShareURL)
		if it.ShareURL == "" {
			continue
		}
		pt, quark := PanTypeFromURL(it.ShareURL)
		if it.PanType == "" {
			it.PanType = pt
		}
		it.IsQuark = quark
		if it.Quality == "" {
			it.Quality = QualityFromTitle(it.Title)
		}
		out = append(out, it)
	}
	return out
}

// NormalizeKeyword 关键词归一化（缓存键与幂等键用）。
func NormalizeKeyword(k string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(k)), " "))
}

// ErrUnsupportedLink 表示粘贴的链接无法识别为可转存的网盘分享链接（BR-1 §4：直接拒绝并说明，不静默吞）。
var ErrUnsupportedLink = errors.New("search: 无法识别的分享链接")

// ClassifyShareLink 解析手动粘贴的分享链接（BR-1 §6）：返回归一化 URL 与网盘类型。
func ClassifyShareLink(raw string) (shareURL, panType string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("%w: 链接为空", ErrUnsupportedLink)
	}
	u, perr := url.Parse(raw)
	if perr != nil || u.Scheme == "" || u.Host == "" {
		return "", "", fmt.Errorf("%w: %q 不是合法 URL", ErrUnsupportedLink, raw)
	}
	pt, _ := PanTypeFromURL(raw)
	if pt == "others" {
		return "", "", fmt.Errorf("%w: %q 不是 115 或夸克分享链接", ErrUnsupportedLink, raw)
	}
	// 规范化：去掉尾部斜杠，保留必要 query（提取码）。
	u.Fragment = ""
	shareURL = strings.TrimRight(u.String(), "/")
	return shareURL, pt, nil
}

// ---------- 聚合器 ----------

// Config 是聚合器参数（BR-1 §3/§5）。
type Config struct {
	PerSourceTimeout time.Duration    // 单源独立超时，默认 4s
	CacheTTL         time.Duration    // 同关键词缓存，默认 10min
	FailThreshold    int              // 连续失败阈值，默认 3
	Now              func() time.Time // 可注入时钟
	InLibrary        func(Item) bool  // 已在库判定（可选）
	OnNotice         func(string)     // 上游变更提示回调（可选）
}

func (c *Config) applyDefaults() {
	if c.PerSourceTimeout <= 0 {
		c.PerSourceTimeout = 4 * time.Second
	}
	if c.CacheTTL <= 0 {
		c.CacheTTL = 10 * time.Minute
	}
	if c.FailThreshold <= 0 {
		c.FailThreshold = 3
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// SourceOutcome 是单来源在一次检索中的结果（BR-1 §4：按来源分组 + 状态）。
type SourceOutcome struct {
	Source    string `json:"source"`
	Status    string `json:"status"` // ok | failed | timeout | backoff | skipped
	ElapsedMS int64  `json:"elapsed_ms"`
	Err       string `json:"error,omitempty"`
	Items     []Item `json:"items"`
}

// Response 是一次检索的结果。
type Response struct {
	RequestID int64           `json:"request_id"`
	Keyword   string          `json:"keyword"`
	ElapsedMS int64           `json:"elapsed_ms"`
	Cached    bool            `json:"cached"`
	Sources   []SourceOutcome `json:"sources"`
}

type cacheEntry struct {
	items     []Item
	expiresAt time.Time
}

type inflight struct {
	done  chan struct{}
	items []Item
	err   error
}

// Aggregator 并发查询所有 enabled 来源，单源独立超时，慢源后台继续并写缓存。
type Aggregator struct {
	st      *store.Store
	sources []Source
	cfg     Config

	mu       sync.Mutex
	cache    map[string]cacheEntry
	running  map[string]*inflight
	sem      map[string]chan struct{} // 每源并发上限 1
	fetchers map[string]Source
}

// New 构造聚合器并登记来源到 source 表（幂等）。
func New(st *store.Store, sources []Source, cfg Config) *Aggregator {
	cfg.applyDefaults()
	a := &Aggregator{
		st: st, sources: sources, cfg: cfg,
		cache:    map[string]cacheEntry{},
		running:  map[string]*inflight{},
		sem:      map[string]chan struct{}{},
		fetchers: map[string]Source{},
	}
	for _, s := range sources {
		m := s.Meta()
		a.fetchers[m.Name] = s
		a.sem[m.Name] = make(chan struct{}, 1)
		if st != nil {
			_ = st.UpsertSource(context.Background(), store.Source{
				Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags,
				Enabled: m.Enabled, Status: "ok",
			})
		}
	}
	return a
}

// Sources 返回已登记来源（含状态，来自 source 表；无库时回退内存元数据）。
func (a *Aggregator) Sources(ctx context.Context) ([]store.Source, error) {
	if a.st != nil {
		return a.st.ListSources(ctx)
	}
	out := make([]store.Source, 0, len(a.sources))
	for _, s := range a.sources {
		m := s.Meta()
		out = append(out, store.Source{Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags, Enabled: m.Enabled, Status: "ok"})
	}
	return out, nil
}

// Register 运行时新增来源适配器（来源可插拔，BR-1.2）。
func (a *Aggregator) Register(s Source) {
	m := s.Meta()
	a.mu.Lock()
	a.sources = append(a.sources, s)
	a.fetchers[m.Name] = s
	a.sem[m.Name] = make(chan struct{}, 1)
	a.mu.Unlock()
	if a.st != nil {
		_ = a.st.UpsertSource(context.Background(), store.Source{Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags, Enabled: m.Enabled, Status: "ok"})
	}
}

// Search 执行一次检索：并发查询、独立超时、按来源分组、记历史、标记已在库。
func (a *Aggregator) Search(ctx context.Context, keyword string) (Response, error) {
	start := a.cfg.Now()
	norm := NormalizeKeyword(keyword)
	resp := Response{Keyword: keyword}

	type pending struct {
		src     Source
		meta    SourceMeta
		ch      chan *inflight
		skipped string
	}
	var jobs []pending

	a.mu.Lock()
	sourcesCopy := append([]Source(nil), a.sources...)
	a.mu.Unlock()

	for _, s := range sourcesCopy {
		m := s.Meta()
		if !m.Enabled {
			resp.Sources = append(resp.Sources, SourceOutcome{Source: m.Name, Status: "skipped", Err: "已停用"})
			continue
		}
		// 退避期内跳过（BR-1 §3）。
		if st, err := a.sourceRow(ctx, m.Name); err == nil {
			if st.BackoffUntil != "" {
				if t, perr := time.Parse(time.RFC3339, st.BackoffUntil); perr == nil && t.After(a.cfg.Now()) {
					resp.Sources = append(resp.Sources, SourceOutcome{Source: m.Name, Status: "backoff", Err: "退避中，稍后重试"})
					continue
				}
			}
		}
		// 缓存命中（BR-1 §3：同关键词缓存 10 分钟）。
		key := m.Name + "|" + norm
		a.mu.Lock()
		if ce, ok := a.cache[key]; ok && a.cfg.Now().Before(ce.expiresAt) {
			items := append([]Item(nil), ce.items...)
			a.mu.Unlock()
			resp.Cached = true
			resp.Sources = append(resp.Sources, SourceOutcome{Source: m.Name, Status: "ok", Items: items})
			continue
		}
		ch := make(chan *inflight, 1)
		if run, ok := a.running[key]; ok {
			ch <- run
		} else {
			run := &inflight{done: make(chan struct{})}
			a.running[key] = run
			go a.runFetch(key, m.Name, s, keyword, run)
			ch <- run
		}
		a.mu.Unlock()
		jobs = append(jobs, pending{src: s, meta: m, ch: ch})
	}

	// 等待每个来源，最多 PerSourceTimeout（慢源后台继续，不阻塞响应）。
	deadline := a.cfg.Now().Add(a.cfg.PerSourceTimeout)
	var wg sync.WaitGroup
	outcomes := make([]SourceOutcome, len(jobs))
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j pending) {
			defer wg.Done()
			run := <-j.ch
			wait := time.Until(deadline)
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-run.done:
				if run.err != nil {
					outcomes[i] = SourceOutcome{Source: j.meta.Name, Status: "failed", Err: run.err.Error()}
				} else {
					outcomes[i] = SourceOutcome{Source: j.meta.Name, Status: "ok", Items: append([]Item(nil), run.items...)}
				}
			case <-timer.C:
				outcomes[i] = SourceOutcome{Source: j.meta.Name, Status: "timeout", Err: "单源超时，后台继续"}
			}
		}(i, j)
	}
	wg.Wait()
	resp.Sources = append(resp.Sources, outcomes...)

	// 排序：按来源 priority 降序，再按名称（分组展示，不做跨来源加权排序）。
	prio := map[string]int{}
	for _, s := range sourcesCopy {
		m := s.Meta()
		prio[m.Name] = m.Priority
	}
	sort.SliceStable(resp.Sources, func(i, j int) bool {
		if prio[resp.Sources[i].Source] != prio[resp.Sources[j].Source] {
			return prio[resp.Sources[i].Source] > prio[resp.Sources[j].Source]
		}
		return resp.Sources[i].Source < resp.Sources[j].Source
	})

	elapsed := a.cfg.Now().Sub(start)
	resp.ElapsedMS = elapsed.Milliseconds()

	// 已在库标记（BR-1 §4 决策 4）。
	if a.cfg.InLibrary != nil {
		for si := range resp.Sources {
			for ii := range resp.Sources[si].Items {
				if a.cfg.InLibrary(resp.Sources[si].Items[ii]) {
					resp.Sources[si].Items[ii] = withInLibrary(resp.Sources[si].Items[ii])
				}
			}
		}
	}

	// 记录检索历史（BR-1.4）。
	if a.st != nil {
		var rows []store.SearchResult
		srcJSON := make([]map[string]any, 0, len(resp.Sources))
		hit := 0
		for _, so := range resp.Sources {
			srcJSON = append(srcJSON, map[string]any{"source": so.Source, "status": so.Status, "count": len(so.Items), "elapsed_ms": so.ElapsedMS, "error": so.Err})
			if so.Status == "ok" {
				hit++
			}
			for _, it := range so.Items {
				rows = append(rows, store.SearchResult{
					Source: so.Source, Title: it.Title, ShareURL: it.ShareURL,
					PanType: it.PanType, Quality: it.Quality, PublishedAt: it.PublishedAt,
				})
			}
		}
		detail, _ := json.Marshal(srcJSON)
		id, err := a.st.InsertSearchRequest(ctx, store.SearchRequest{
			Keyword: keyword, KeywordNorm: norm, StartedAt: start.UTC().Format(time.RFC3339),
			ElapsedMS: resp.ElapsedMS, HitSources: hit, SourceCount: len(resp.Sources), DetailJSON: string(detail),
		}, rows)
		if err != nil {
			return resp, fmt.Errorf("search: 记录检索历史: %w", err)
		}
		resp.RequestID = id
	}
	return resp, nil
}

// withInLibrary 返回带「已在库」标记的条目（BR-1 §4 决策 4）。
func withInLibrary(it Item) Item {
	it.InLibrary = true
	return it
}

// IsInLibrary 判定条目是否已被标记为「已在库」。
func IsInLibrary(it Item) bool { return it.InLibrary }

func (a *Aggregator) sourceRow(ctx context.Context, name string) (store.Source, error) {
	if a.st == nil {
		return store.Source{}, errors.New("no store")
	}
	return a.st.GetSource(ctx, name)
}

// runFetch 在单源并发上限 1 下执行抓取；慢源后台继续，结果写缓存并记录来源状态（BR-1 §3/§5）。
func (a *Aggregator) runFetch(key, name string, s Source, keyword string, run *inflight) {
	sem := a.sem[name]
	sem <- struct{}{}
	defer func() { <-sem }()

	items, err := s.Fetch(context.Background(), keyword)
	if err == nil {
		items = Normalize(name, items)
	}

	a.mu.Lock()
	if err == nil {
		a.cache[key] = cacheEntry{items: items, expiresAt: a.cfg.Now().Add(a.cfg.CacheTTL)}
	}
	run.items = items
	run.err = err
	delete(a.running, key)
	a.mu.Unlock()

	// 来源状态落库：成功一次恢复 ok，连续 N 次 failed（BR-1.5）。
	if a.st != nil {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		if _, rerr := a.st.RecordSourceResult(context.Background(), name, err == nil, errText, a.cfg.FailThreshold); rerr != nil {
			// 记录状态失败不影响检索结果
			_ = rerr
		}
	}
	close(run.done)
}

// ---------- 上游来源变更提示（BR-1 §8） ----------

type atomFeed struct {
	Entries []struct {
		ID      string `xml:"id"`
		Title   string `xml:"title"`
		Updated string `xml:"updated"`
	} `xml:"entry"`
}

// ParseUpstreamFeed 解析 GitHub commits atom 源，产出「上游来源变更提示」。
// 只产出提示，不自动改代码（BR-1 §8）。kind 由 commit 标题启发式判定。
func ParseUpstreamFeed(repo, body string) ([]store.UpstreamNotice, error) {
	var feed atomFeed
	if err := xml.Unmarshal([]byte(body), &feed); err != nil {
		return nil, fmt.Errorf("search: 解析上游 atom 源: %w", err)
	}
	var out []store.UpstreamNotice
	for _, e := range feed.Entries {
		title := strings.TrimSpace(e.Title)
		if title == "" {
			continue
		}
		kind := classifyCommitTitle(title)
		plugin := extractPluginName(title)
		sha := strings.TrimPrefix(strings.TrimSpace(e.ID), "tag:github.com,2008:Grit::Commit/")
		if sha == "" {
			sha = strings.TrimSpace(e.ID)
		}
		if len(sha) > 40 {
			sha = sha[len(sha)-40:]
		}
		out = append(out, store.UpstreamNotice{Repo: repo, SHA: sha, Kind: kind, Plugin: plugin, Title: title})
	}
	return out, nil
}

func classifyCommitTitle(title string) string {
	lower := strings.ToLower(title)
	switch {
	case strings.Contains(lower, "移除") || strings.Contains(lower, "删除") || strings.Contains(lower, "remove"):
		return "removed"
	case strings.Contains(lower, "新增") || strings.Contains(lower, "添加") || strings.Contains(lower, "add plugin") || strings.Contains(lower, "add "):
		return "added"
	case strings.Contains(lower, "修复") || strings.Contains(lower, "fix"):
		return "fixed"
	default:
		return "other"
	}
}

var pluginNameRe = regexp.MustCompile(`plugin/([a-zA-Z0-9_\-]+)|新增插件\s*([a-zA-Z0-9_\-]+)|新插件\s*([a-zA-Z0-9_\-]+)`)

func extractPluginName(title string) string {
	m := pluginNameRe.FindStringSubmatch(title)
	if m == nil {
		return ""
	}
	for _, g := range m[1:] {
		if g != "" {
			return g
		}
	}
	return ""
}

// SyncUpstreamNotices 拉取上游 atom 源并幂等写入提示表（每日一次，低频）。
func SyncUpstreamNotices(ctx context.Context, st *store.Store, client *http.Client, repo, feedURL string) (added int, newOnes []store.UpstreamNotice, err error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("search: 拉取上游 %s: %w", feedURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, nil, fmt.Errorf("search: 拉取上游 %s: HTTP %d", feedURL, resp.StatusCode)
	}
	buf := make([]byte, 0, 1<<20)
	tmp := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > 4<<20 {
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	notices, err := ParseUpstreamFeed(repo, string(buf))
	if err != nil {
		return 0, nil, err
	}
	for _, n := range notices {
		isNew, ierr := st.InsertUpstreamNotice(ctx, n)
		if ierr != nil {
			return added, newOnes, ierr
		}
		if isNew {
			added++
			newOnes = append(newOnes, n)
		}
	}
	return added, newOnes, nil
}
