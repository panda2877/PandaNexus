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
	"strconv"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/store"
)

// 来源健康态（BR-1 §4）。
const (
	SourceHealthOK       = "ok"
	SourceHealthDegraded = "degraded"
	SourceHealthFailed   = "failed"
	SourceHealthDisabled = "disabled"

	DefaultFailThreshold   = 3
	DefaultEmptyStreakHint = 3
)

// Item 是归一化后的资源条目（BR-1 需求细化 §2.3）。
type Item struct {
	ItemID         string `json:"item_id,omitempty"`
	Title          string `json:"title"`
	ShareURL       string `json:"share_url"`
	PanType        string `json:"pan_type"` // 115 | quark | baidu | other | magnet | torrent
	Quality        string `json:"quality"`  // 4K | 2160p | 1080p | 720p | 未知
	IsQuark        bool   `json:"is_quark"`
	Source         string `json:"source"`
	PublishedAt    string `json:"published_at,omitempty"`
	Size           string `json:"size,omitempty"`
	ExtractCode    string `json:"extract_code,omitempty"`
	InfoHash       string `json:"infohash,omitempty"`
	Landing        string `json:"landing,omitempty"` // transfer | offline | display
	InLibrary      bool   `json:"in_library"`
	InLibraryLevel string `json:"in_library_level,omitempty"` // resource | title
	InLibraryNote  string `json:"in_library_note,omitempty"`
	LibraryCount   int    `json:"library_count,omitempty"` // 片名级：媒体库同片名条目数
	// AlsoInSources 列出除本来源外还命中同一资源的其他来源名（去重、稳定顺序；仅提示，不合并条目）。
	AlsoInSources []string `json:"also_in_sources,omitempty"`
}

// SourceMeta 是来源的元数据（BR-1 §1）。
type SourceMeta struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // tg-channel | site | rss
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

// Normalize 归一化条目：补 Source / PanType / IsQuark / Quality，丢弃无效条目。
func Normalize(source string, items []Item) []Item {
	out, _ := NormalizeWithStats(source, items)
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
	PerSourceTimeout   time.Duration    // 单源独立超时，默认 4s
	AnimeSourceTimeout time.Duration    // 纯动漫源单源超时上限（秒），默认 6s；仅在小于 PerSourceTimeout 时生效
	CacheTTL           time.Duration    // 同关键词缓存，默认 10min
	FailThreshold      int              // 连续失败阈值，默认 3
	EmptyStreakHint    int              // 空结果连续次数提示阈值，默认 3
	Now                func() time.Time // 可注入时钟
	InLibrary          func(Item) bool  // 已在库判定（可选，资源级简单回调；保留兼容）
	// InLibraryDetail 已在库二级判定（可选）：level=resource|title，note 为提示文案。
	// 设置后优先于 InLibrary。
	InLibraryDetail func(Item) (level, note string, ok bool)
	OnNotice        func(string) // 上游变更提示回调（可选）
}

func (c *Config) applyDefaults() {
	if c.PerSourceTimeout <= 0 {
		c.PerSourceTimeout = 4 * time.Second
	}
	if c.AnimeSourceTimeout <= 0 {
		c.AnimeSourceTimeout = 6 * time.Second
	}
	if c.CacheTTL <= 0 {
		c.CacheTTL = 10 * time.Minute
	}
	if c.FailThreshold <= 0 {
		c.FailThreshold = DefaultFailThreshold
	}
	if c.EmptyStreakHint <= 0 {
		c.EmptyStreakHint = DefaultEmptyStreakHint
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// SourceOutcome 是单来源在一次检索中的结果（BR-1 §4：按来源分组 + 状态）。
type SourceOutcome struct {
	Source       string `json:"source"`
	Status       string `json:"status"`           // ok | degraded | failed | timeout | backoff | skipped
	Health       string `json:"health,omitempty"` // ok | degraded | failed | disabled（来源健康态）
	FailCount    int    `json:"fail_count,omitempty"`
	EmptyStreak  int    `json:"empty_streak,omitempty"`
	Hint         string `json:"hint,omitempty"` // empty_streak：连续空结果提示
	InvalidCount int    `json:"invalid_count,omitempty"`
	ElapsedMS    int64  `json:"elapsed_ms"`
	Err          string `json:"error,omitempty"`
	Items        []Item `json:"items"`
}

// Response 是一次检索的结果。
type Response struct {
	RequestID       int64           `json:"request_id"`
	Keyword         string          `json:"keyword"`
	Type            string          `json:"type,omitempty"`
	Year            string          `json:"year,omitempty"`
	ElapsedMS       int64           `json:"elapsed_ms"`
	TotalValid      int             `json:"total_valid"`
	InvalidCount    int             `json:"invalid_count"`
	Cached          bool            `json:"cached"`
	Scope           string          `json:"scope,omitempty"`             // all | pan | anime（检索来源范围）
	ExcludedByScope int             `json:"excluded_by_scope,omitempty"` // 因 scope 筛选未请求的来源数
	Sources         []SourceOutcome `json:"sources"`
}

type cacheEntry struct {
	items     []Item
	invalid   int
	expiresAt time.Time
}

type inflight struct {
	done      chan struct{}
	items     []Item
	invalid   int
	elapsedMS int64
	err       error
}

// Aggregator 并发查询所有 enabled 来源，单源独立超时（context 取消），每源并发上限 1。
type Aggregator struct {
	st      *store.Store
	sources []Source
	cfg     Config

	mu          sync.Mutex
	cache       map[string]cacheEntry
	running     map[string]*inflight
	sem         map[string]chan struct{} // 每源并发上限 1
	fetchers    map[string]Source
	enabled     map[string]bool // 运行期启停（与 source 表同步）
	failStreak  map[string]int
	emptyStreak map[string]int
}

// New 构造聚合器并登记来源到 source 表（幂等）。
func New(st *store.Store, sources []Source, cfg Config) *Aggregator {
	cfg.applyDefaults()
	a := &Aggregator{
		st: st, sources: sources, cfg: cfg,
		cache:       map[string]cacheEntry{},
		running:     map[string]*inflight{},
		sem:         map[string]chan struct{}{},
		fetchers:    map[string]Source{},
		enabled:     map[string]bool{},
		failStreak:  map[string]int{},
		emptyStreak: map[string]int{},
	}
	for _, s := range sources {
		m := s.Meta()
		a.fetchers[m.Name] = s
		a.sem[m.Name] = make(chan struct{}, 1)
		enabled := m.Enabled
		if st != nil {
			// 已存在的来源以库中启停为准（含手动停用与自动停用），避免重启 Upsert 把停用状态冲回配置默认值。
			if existing, err := st.GetSource(context.Background(), m.Name); err == nil {
				enabled = existing.Enabled
			}
			_ = st.UpsertSource(context.Background(), store.Source{
				Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags,
				Enabled: enabled, Status: "ok",
			})
		}
		a.enabled[m.Name] = enabled
	}
	// 运行期启停以 source 表为准（保留后台已手动停用的状态）。
	if st != nil {
		if rows, err := st.ListSources(context.Background()); err == nil {
			for _, row := range rows {
				if _, ok := a.fetchers[row.Name]; ok {
					a.enabled[row.Name] = row.Enabled
					a.failStreak[row.Name] = row.FailCount
					a.emptyStreak[row.Name] = row.EmptyStreak
				}
			}
		}
	}
	return a
}

// Sources 返回已登记来源（含状态，来自 source 表；无库时回退内存元数据）。
func (a *Aggregator) Sources(ctx context.Context) ([]store.Source, error) {
	if a.st != nil {
		rows, err := a.st.ListSources(ctx)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		enabledCopy := make(map[string]bool, len(a.enabled))
		for k, v := range a.enabled {
			enabledCopy[k] = v
		}
		a.mu.Unlock()
		for i := range rows {
			if v, ok := enabledCopy[rows[i].Name]; ok {
				rows[i].Enabled = v
			}
			if !rows[i].Enabled {
				rows[i].Status = SourceHealthDisabled
			}
		}
		return rows, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]store.Source, 0, len(a.sources))
	for _, s := range a.sources {
		m := s.Meta()
		en := m.Enabled
		if v, ok := a.enabled[m.Name]; ok {
			en = v
		}
		status := HealthFromFailCount(a.failStreak[m.Name], a.cfg.FailThreshold)
		if !en {
			status = SourceHealthDisabled
		}
		es := a.emptyStreak[m.Name]
		src := store.Source{Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags, Enabled: en, Status: status, FailCount: a.failStreak[m.Name], EmptyStreak: es}
		if es >= a.cfg.EmptyStreakHint && es > 0 {
			src.Hint = "empty_streak"
		}
		out = append(out, src)
	}
	return out, nil
}

// Has 判断来源名是否已注册为适配器（采纳上游提示时避免重复注册）。
func (a *Aggregator) Has(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.fetchers[name]
	return ok
}

// Register 运行时新增来源适配器（来源可插拔，BR-1.2）。
func (a *Aggregator) Register(s Source) {
	m := s.Meta()
	a.mu.Lock()
	if _, dup := a.fetchers[m.Name]; dup {
		// 同名来源：覆盖适配器，不重复追加到 sources（避免检索重复分组）。
		a.fetchers[m.Name] = s
		for i := range a.sources {
			if a.sources[i].Meta().Name == m.Name {
				a.sources[i] = s
				break
			}
		}
		a.mu.Unlock()
		return
	}
	a.sources = append(a.sources, s)
	a.fetchers[m.Name] = s
	a.sem[m.Name] = make(chan struct{}, 1)
	if _, ok := a.enabled[m.Name]; !ok {
		a.enabled[m.Name] = m.Enabled
	}
	a.mu.Unlock()
	if a.st != nil {
		_ = a.st.UpsertSource(context.Background(), store.Source{Name: m.Name, Kind: m.Kind, Priority: m.Priority, Tags: m.Tags, Enabled: m.Enabled, Status: "ok"})
	}
}

// Query 是一次检索的输入（BR-1 需求细化 §2.1）。
type Query struct {
	Keyword string `json:"keyword"`
	Type    string `json:"type,omitempty"` // "" | movie | tv | anime | variety | documentary | short
	Year    string `json:"year,omitempty"`
	Scope   string `json:"scope,omitempty"` // "" | all（默认全部来源）| pan（仅网盘/综合源）| anime（仅动漫源）
}

// NormalizeScope 归一化来源范围参数（非法值回退全部来源）。
func NormalizeScope(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "pan":
		return "pan"
	case "anime":
		return "anime"
	default:
		return "all"
	}
}

// IsAnimeSource 判断是否为纯动漫专用来源（依据 tags 中的 anime 标签或动漫类 kind）。
// 动漫 RSS 源搜真人影视时命中率低且容易超时，供 scope 过滤与独立超时判断共用。
func IsAnimeSource(meta SourceMeta) bool {
	switch strings.ToLower(strings.TrimSpace(meta.Kind)) {
	case "mikan", "dmhy", "acgrip", "nyaa", "anibt", "animegarden":
		return true
	}
	for _, t := range strings.Split(strings.ToLower(meta.Tags), ",") {
		if strings.TrimSpace(t) == "anime" {
			return true
		}
	}
	return false
}

// Search 执行一次检索（仅关键词；等价于 SearchQuery(Query{Keyword: keyword})）。
func (a *Aggregator) Search(ctx context.Context, keyword string) (Response, error) {
	return a.SearchQuery(ctx, Query{Keyword: keyword})
}

func (a *Aggregator) sourceEnabled(name string, fallback bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if v, ok := a.enabled[name]; ok {
		return v
	}
	return fallback
}

// AutoDisableSource 后台探活自动停用：落库 enabled=false, auto_disabled=1 并同步运行期开关。
func (a *Aggregator) AutoDisableSource(ctx context.Context, name string) error {
	if a.st != nil {
		if err := a.st.SetSourceAutoState(ctx, name, false, true); err != nil {
			return err
		}
	}
	a.mu.Lock()
	a.enabled[name] = false
	a.mu.Unlock()
	return nil
}

// AutoEnableSource 后台复活探测成功后自动启用：落库 enabled=true, auto_disabled=0 并同步运行期开关。
func (a *Aggregator) AutoEnableSource(ctx context.Context, name string) error {
	if a.st != nil {
		if err := a.st.SetSourceAutoState(ctx, name, true, false); err != nil {
			return err
		}
	}
	a.mu.Lock()
	a.enabled[name] = true
	a.mu.Unlock()
	return nil
}

// HasAdapter 判断来源名是否有当前已注册的适配器。
func (a *Aggregator) HasAdapter(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.fetchers[name]
	return ok
}

// SearchQuery 执行一次带筛选条件的检索：并发查询、独立超时、按来源分组、记历史、标记已在库。
// 每次调用都写入一条新的检索历史（不覆盖旧记录），重跑由调用方用原 Query 再次调用本方法。
func (a *Aggregator) SearchQuery(ctx context.Context, q Query) (Response, error) {
	keyword := q.Keyword
	start := a.cfg.Now()
	norm := NormalizeKeyword(keyword)
	scope := NormalizeScope(q.Scope)
	resp := Response{Keyword: keyword, Type: q.Type, Year: q.Year, Scope: scope}

	type pending struct {
		meta SourceMeta
		ch   chan *inflight
	}
	var jobs []pending

	a.mu.Lock()
	sourcesCopy := append([]Source(nil), a.sources...)
	a.mu.Unlock()

	for _, s := range sourcesCopy {
		m := s.Meta()
		if scope != "all" {
			an := IsAnimeSource(m)
			if (scope == "anime" && !an) || (scope == "pan" && an) {
				resp.ExcludedByScope++
				continue
			}
		}
		if !a.sourceEnabled(m.Name, m.Enabled) {
			out := SourceOutcome{Source: m.Name, Status: "skipped", Health: SourceHealthDisabled, Items: []Item{}}
			a.fillSourceHealth(ctx, &out)
			out.Status = "skipped"
			out.Health = SourceHealthDisabled
			a.fillEmptyStreak(m.Name, &out)
			resp.Sources = append(resp.Sources, out)
			continue
		}
		// 已判失效（failed）的源在退避期内跳过；degraded 仍会重试以便累计连续失败/恢复。
		if st, err := a.sourceRow(ctx, m.Name); err == nil {
			if st.FailCount >= a.cfg.FailThreshold && st.BackoffUntil != "" {
				if t, perr := time.Parse(time.RFC3339, st.BackoffUntil); perr == nil && t.After(a.cfg.Now()) {
					out := SourceOutcome{Source: m.Name, Status: "backoff", Health: SourceHealthFailed, FailCount: st.FailCount, Err: "该来源已失效（退避中）", Items: []Item{}}
					a.fillSourceHealth(ctx, &out)
					if out.Health == "" {
						out.Health = SourceHealthFailed
					}
					a.fillEmptyStreak(m.Name, &out)
					resp.Sources = append(resp.Sources, out)
					continue
				}
			}
		}
		// 缓存命中（BR-1 §3：同关键词缓存 10 分钟）；Type/Year 仅透传与记录，不影响抓取。
		key := m.Name + "|" + norm
		a.mu.Lock()
		if ce, ok := a.cache[key]; ok && a.cfg.Now().Before(ce.expiresAt) {
			items := append([]Item{}, ce.items...)
			invalid := ce.invalid
			a.mu.Unlock()
			resp.Cached = true
			out := SourceOutcome{Source: m.Name, Status: "ok", Items: items, InvalidCount: invalid}
			a.fillSourceHealth(ctx, &out)
			a.fillEmptyStreak(m.Name, &out)
			resp.Sources = append(resp.Sources, out)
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
		jobs = append(jobs, pending{meta: m, ch: ch})
	}

	// 等待每个来源；单源超时由 runFetch 的 context 控制（超时/取消记为失败）。
	var wg sync.WaitGroup
	outcomes := make([]SourceOutcome, len(jobs))
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j pending) {
			defer wg.Done()
			run := <-j.ch
			select {
			case <-run.done:
				if run.err != nil {
					status := "failed"
					if errors.Is(run.err, context.DeadlineExceeded) {
						status = "timeout"
					}
					outcomes[i] = SourceOutcome{Source: j.meta.Name, Status: status, Err: run.err.Error(), ElapsedMS: run.elapsedMS, Items: []Item{}}
				} else {
					outcomes[i] = SourceOutcome{
						Source: j.meta.Name, Status: "ok",
						Items:        append([]Item(nil), run.items...),
						InvalidCount: run.invalid, ElapsedMS: run.elapsedMS,
					}
				}
			case <-ctx.Done():
				outcomes[i] = SourceOutcome{Source: j.meta.Name, Status: "failed", Err: ctx.Err().Error(), Items: []Item{}}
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

	// 补齐每源 fail_count / health / empty_streak（存储为准）。
	for i := range resp.Sources {
		if resp.Sources[i].Status == "skipped" {
			resp.Sources[i].Health = SourceHealthDisabled
			resp.Sources[i].Items = []Item{}
			a.fillEmptyStreak(resp.Sources[i].Source, &resp.Sources[i])
			continue
		}
		a.fillSourceHealth(ctx, &resp.Sources[i])
		a.fillEmptyStreak(resp.Sources[i].Source, &resp.Sources[i])
	}

	// 已在库标记（资源级 + 片名级；判定失败按未入库）。
	a.markInLibrary(ctx, &resp, q.Year)

	// 跨来源同一资源提示（只标注，不改分组结构与顺序）。
	annotateAlsoInSources(resp.Sources)

	// 总计：有效结果数 + 丢弃的无效条目数。
	totalValid, totalInvalid := 0, 0
	for _, so := range resp.Sources {
		totalValid += len(so.Items)
		totalInvalid += so.InvalidCount
	}
	resp.TotalValid = totalValid
	resp.InvalidCount = totalInvalid

	elapsed := a.cfg.Now().Sub(start)
	resp.ElapsedMS = elapsed.Milliseconds()

	// 记录检索历史（BR-1.4）：每次调用写一条新记录，不覆盖旧记录。
	if a.st != nil {
		var rows []store.SearchResult
		srcJSON := make([]map[string]any, 0, len(resp.Sources))
		hit := 0
		for _, so := range resp.Sources {
			srcJSON = append(srcJSON, map[string]any{
				"source": so.Source, "status": so.Status, "health": so.Health,
				"fail_count": so.FailCount, "empty_streak": so.EmptyStreak, "hint": so.Hint,
				"count": len(so.Items), "invalid_count": so.InvalidCount,
				"elapsed_ms": so.ElapsedMS, "error": so.Err,
			})
			if so.Status == "ok" {
				hit++
			}
			for _, it := range so.Items {
				rows = append(rows, store.SearchResult{
					Source: so.Source, Title: it.Title, ShareURL: it.ShareURL,
					PanType: it.PanType, Quality: it.Quality, ExtractCode: it.ExtractCode,
					InfoHash: it.InfoHash, Size: it.Size, Landing: it.Landing,
					InLibrary: it.InLibrary, InLibraryLevel: it.InLibraryLevel,
					PublishedAt: it.PublishedAt,
				})
			}
		}
		detail, _ := json.Marshal(srcJSON)
		id, err := a.st.InsertSearchRequest(ctx, store.SearchRequest{
			Keyword: keyword, KeywordNorm: norm, Type: q.Type, Year: q.Year,
			StartedAt: start.UTC().Format(time.RFC3339),
			ElapsedMS: resp.ElapsedMS, HitSources: hit, SourceCount: len(resp.Sources), DetailJSON: string(detail),
		}, rows)
		if err != nil {
			return resp, fmt.Errorf("search: 记录检索历史: %w", err)
		}
		resp.RequestID = id
	}
	return resp, nil
}

// markInLibrary 为结果打「已在库」标记：
//   - 资源级：HasLandedURL(链接, infohash)，命中 → InLibrary=true, level=resource；
//   - 片名级：CountLibraryItemsByTitle(title, year) → LibraryCount 与 level=title；
//   - 两个判定失败都按未入库处理。
func (a *Aggregator) markInLibrary(ctx context.Context, resp *Response, yearStr string) {
	year := parseYear(yearStr)
	titleCounts := map[string]int{}
	for si := range resp.Sources {
		for ii := range resp.Sources[si].Items {
			it := &resp.Sources[si].Items[ii]
			resourceHit := false
			if a.st != nil {
				if ok, err := a.st.HasLandedURL(ctx, it.ShareURL, it.InfoHash); err == nil && ok {
					resourceHit = true
				}
			}
			if resourceHit {
				it.InLibrary = true
				it.InLibraryLevel = "resource"
			} else if a.cfg.InLibraryDetail != nil {
				if level, note, ok := a.cfg.InLibraryDetail(*it); ok {
					it.InLibrary = true
					it.InLibraryLevel = level
					it.InLibraryNote = note
				}
			} else if a.cfg.InLibrary != nil && a.cfg.InLibrary(*it) {
				it.InLibrary = true
				it.InLibraryLevel = "resource"
			}

			if a.st != nil && strings.TrimSpace(it.Title) != "" {
				key := it.Title
				count, seen := titleCounts[key]
				if !seen {
					c, err := a.st.CountLibraryItemsByTitle(ctx, key, year)
					if err != nil {
						c = 0
					}
					count = c
					titleCounts[key] = count
				}
				if count > 0 {
					it.LibraryCount = count
					if !it.InLibrary {
						it.InLibrary = true
						it.InLibraryLevel = "title"
						it.InLibraryNote = fmt.Sprintf("片名匹配：媒体库已有 %d 条", count)
					}
				}
			}
		}
	}
}

func parseYear(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	digits := make([]byte, 0, 4)
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits = append(digits, byte(r))
			if len(digits) == 4 {
				break
			}
		}
	}
	if len(digits) < 4 {
		return 0
	}
	y, err := strconv.Atoi(string(digits))
	if err != nil {
		return 0
	}
	return y
}

// withInLibrary 返回带「已在库」标记的条目（BR-1 §4 决策 4）。
func withInLibrary(it Item) Item {
	it.InLibrary = true
	return it
}

// IsInLibrary 判定条目是否已被标记为「已在库」。
func IsInLibrary(it Item) bool { return it.InLibrary }

// recordCall 更新内存与存储中的来源健康/空结果计数（不自动停用、不自动删除）。
func (a *Aggregator) recordCall(ctx context.Context, name string, ok bool, itemCount int, errText string) {
	a.mu.Lock()
	if ok {
		a.failStreak[name] = 0
		if itemCount == 0 {
			a.emptyStreak[name]++
		} else {
			a.emptyStreak[name] = 0
		}
	} else {
		a.failStreak[name]++
		a.emptyStreak[name] = 0
	}
	a.mu.Unlock()
	if a.st != nil {
		_, _ = a.st.RecordSourceCall(ctx, name, ok, itemCount, errText, a.cfg.FailThreshold, a.cfg.EmptyStreakHint)
	}
}

func (a *Aggregator) sourceRow(ctx context.Context, name string) (store.Source, error) {
	if a.st == nil {
		return store.Source{}, errors.New("no store")
	}
	return a.st.GetSource(ctx, name)
}

// runFetch 在单源并发上限 1 下执行抓取（单源独立超时 + context 取消），
// 结果写缓存并记录来源状态（BR-1 §3/§4）。
func (a *Aggregator) runFetch(key, name string, s Source, keyword string, run *inflight) {
	a.mu.Lock()
	sem := a.sem[name]
	a.mu.Unlock()
	if sem == nil {
		sem = make(chan struct{}, 1)
		a.mu.Lock()
		if a.sem[name] == nil {
			a.sem[name] = sem
		}
		a.mu.Unlock()
	}
	sem <- struct{}{}
	defer func() { <-sem }()

	started := a.cfg.Now()
	timeout := a.cfg.PerSourceTimeout
	if meta := s.Meta(); IsAnimeSource(meta) && a.cfg.AnimeSourceTimeout > 0 && a.cfg.AnimeSourceTimeout < timeout {
		timeout = a.cfg.AnimeSourceTimeout
	}
	fetchCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	items, err := s.Fetch(fetchCtx, keyword)
	if err == nil && fetchCtx.Err() != nil {
		// 适配器吞掉了取消也要识别为超时失败。
		err = fetchCtx.Err()
	}
	invalid := 0
	if err == nil {
		items, invalid = NormalizeWithStats(name, items)
	} else {
		items = nil
	}
	elapsedMS := a.cfg.Now().Sub(started).Milliseconds()
	errText := ""
	if err != nil {
		errText = err.Error()
	}

	// 来源状态落库：失败 1 次起 degraded、达到阈值 failed，成功一次恢复 ok 并清零。
	a.recordCall(context.Background(), name, err == nil, len(items), errText)

	a.mu.Lock()
	if err == nil {
		a.cache[key] = cacheEntry{items: append([]Item(nil), items...), invalid: invalid, expiresAt: a.cfg.Now().Add(a.cfg.CacheTTL)}
	}
	run.items = items
	run.invalid = invalid
	run.elapsedMS = elapsedMS
	run.err = err
	delete(a.running, key)
	a.mu.Unlock()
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
