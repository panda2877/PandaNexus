package organize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// IMDBSearcher 是可选的 IMDb ID 检索能力（真实 TMDB searcher 实现，假实现可不实现）。
type IMDBSearcher interface {
	SearchByIMDB(ctx context.Context, imdbID string) ([]Candidate, error)
}

// InboxEntry 是待整理目录下的一个媒体文件条目。
type InboxEntry struct {
	Path  string `json:"path"` // 相对媒体根目录的 slash 路径
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

// Lister 列出待整理目录的媒体文件（本地桩用 LocalLister；真实环境用 115 目录适配器）。
type Lister interface {
	List(ctx context.Context, dir string) ([]InboxEntry, error)
}

// LocalLister 在本地文件系统扫描待整理目录（递归最多 3 层，跳过隐藏文件）。
type LocalLister struct {
	Root string
}

func (l LocalLister) List(_ context.Context, dir string) ([]InboxEntry, error) {
	if dir == "" {
		dir = "待整理"
	}
	var out []InboxEntry
	var walk func(rel string, depth int) error
	walk = func(rel string, depth int) error {
		abs := filepath.Join(l.Root, filepath.FromSlash(rel))
		entries, err := os.ReadDir(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			p := path.Join(rel, name)
			if e.IsDir() {
				if depth < 3 {
					if err := walk(p, depth+1); err != nil {
						return err
					}
				}
				continue
			}
			out = append(out, InboxEntry{Path: p, Name: name})
		}
		return nil
	}
	if err := walk(dir, 1); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// mediaExt 是会被整理的媒体文件后缀白名单。
var mediaExt = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".ts": true, ".m2ts": true,
	".wmv": true, ".flv": true, ".rmvb": true, ".webm": true, ".mpg": true, ".mpeg": true, ".m4v": true,
}

// IsMediaFile 判断文件名是否为可整理的媒体文件（附属文件/非媒体文件返回 false）。
func IsMediaFile(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" || nonMediaExt[ext] {
		return false
	}
	return mediaExt[ext]
}

// listInbox 列出待整理目录的媒体文件（默认 LocalLister）。
func (s *Service) listInbox(ctx context.Context) ([]InboxEntry, error) {
	lister := s.lister
	if lister == nil {
		lister = LocalLister{Root: s.cfg.Root}
	}
	entries, err := lister.List(ctx, s.cfg.InboxDir)
	if err != nil {
		return nil, err
	}
	out := make([]InboxEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir || !IsMediaFile(e.Name) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// SetLister 覆盖待整理目录列举器（真实 115 目录适配 / 测试用）。
func (s *Service) SetLister(l Lister) {
	s.lister = l
	s.setInboxCache(nil)
	s.inboxCacheMu.Lock()
	s.inboxCacheReady = false
	s.inboxCacheMu.Unlock()
}

// ErrOrganizeBlocked 表示 115 账号处于风控冷却期，本轮整理扫描被短路（不调 lister/searcher）。
var ErrOrganizeBlocked = errors.New("整理扫描：115 账号风控冷却中，稍后重试")

// Scan 扫描待整理目录并逐个整理（BR-3 §1 / 定时兜底入口）。
// 每个条目按 p115_path 关联 media_item（不存在则新建），再走 Organize 全流程。
func (s *Service) Scan(ctx context.Context) ([]Result, error) {
	if s.cfg.Blocked != nil && s.cfg.Blocked(ctx) {
		return nil, ErrOrganizeBlocked
	}
	entries, err := s.listInbox(ctx)
	if err != nil {
		return nil, err
	}
	// 可正常列举待整理目录 → 说明账号未处于限流冷却，解除 115 限流告警（BR-7.5）。
	s.resolveAlert(ctx, health.AlertKeyRateLimit115, "115 限流已恢复", "整理扫描可正常列举待整理目录")
	now := s.cfg.Now()
	s.trackInboxEntries(ctx, entries, now)
	var results []Result
	gone := make(map[string]bool, len(entries))
	for _, e := range entries {
		var mediaItemID int64
		if s.st != nil {
			m, err := s.st.GetMediaItemByP115Path(ctx, e.Path)
			switch {
			case err == nil:
				mediaItemID = m.ID
			case errors.Is(err, sql.ErrNoRows):
				id, ierr := s.st.InsertMediaItem(ctx, store.MediaItem{P115Path: e.Path})
				if ierr != nil {
					results = append(results, Result{State: StateFailed, Reason: "insert_media_item: " + ierr.Error()})
					continue
				}
				mediaItemID = id
			default:
				results = append(results, Result{State: StateFailed, Reason: "get_media_item: " + err.Error()})
				continue
			}
		}
		res, err := s.Organize(ctx, mediaItemID, e.Path)
		if err != nil {
			res = Result{MediaItemID: mediaItemID, State: StateFailed, Reason: err.Error()}
		}
		if res.State == StateDone || res.State == StateUnmatched {
			gone[e.Path] = true // 已移出待整理目录，不再计入滞留
		}
		results = append(results, res)
	}
	s.checkStuckInInbox(ctx, entries, gone, now)
	left := make([]InboxEntry, 0, len(entries))
	for _, e := range entries {
		if !gone[e.Path] {
			left = append(left, e)
		}
	}
	s.setInboxCache(left)
	return results, nil
}

// trackInboxEntries 记录本轮待整理条目的首次出现时间，并清理已消失的条目（BR-7.5）。
// 首次出现时间与清理均同步落 SQLite（br7_state），重启后延续不重计。
func (s *Service) trackInboxEntries(ctx context.Context, entries []InboxEntry, now time.Time) {
	s.stuckMu.Lock()
	defer s.stuckMu.Unlock()
	if s.inboxFirstSeen == nil {
		s.inboxFirstSeen = map[string]time.Time{}
	}
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		present[e.Path] = true
		if _, ok := s.inboxFirstSeen[e.Path]; !ok {
			s.inboxFirstSeen[e.Path] = now
			if s.st != nil {
				if err := s.st.SetInboxFirstSeen(ctx, e.Path, now); err != nil {
					log.Printf("organize: 持久化待整理首见时间失败（%s）: %v", e.Path, err)
				}
			}
		}
	}
	for p := range s.inboxFirstSeen {
		if !present[p] {
			delete(s.inboxFirstSeen, p)
			if s.st != nil {
				if err := s.st.DeleteInboxFirstSeen(ctx, p); err != nil {
					log.Printf("organize: 清理已消失条目的首见时间失败（%s）: %v", p, err)
				}
			}
		}
	}
}

// checkStuckInInbox 判断是否有待整理条目滞留超过阈值：有则 Raise warning，全部清空/恢复则 Resolve。
func (s *Service) checkStuckInInbox(ctx context.Context, entries []InboxEntry, gone map[string]bool, now time.Time) {
	threshold := s.cfg.StuckThreshold
	if threshold <= 0 {
		threshold = time.Hour
	}
	s.stuckMu.Lock()
	var stuck int
	var oldestPath string
	var oldest time.Time
	for _, e := range entries {
		if gone[e.Path] {
			continue
		}
		first, ok := s.inboxFirstSeen[e.Path]
		if !ok {
			continue
		}
		if now.Sub(first) >= threshold {
			stuck++
			if oldest.IsZero() || first.Before(oldest) {
				oldest = first
				oldestPath = e.Path
			}
		}
	}
	for p := range gone {
		delete(s.inboxFirstSeen, p)
		if s.st != nil {
			if err := s.st.DeleteInboxFirstSeen(ctx, p); err != nil {
				log.Printf("organize: 清理已离场条目的首见时间失败（%s）: %v", p, err)
			}
		}
	}
	s.stuckMu.Unlock()
	if stuck > 0 {
		s.raiseAlert(ctx, health.AlertKeyOrganizeStuck, "资源卡在待整理",
			fmt.Sprintf("待整理目录有 %d 个条目停留超过 %s（最久：%s，已停留 %s）",
				stuck, threshold, oldestPath, now.Sub(oldest).Round(time.Second)))
		return
	}
	s.resolveAlert(ctx, health.AlertKeyOrganizeStuck, "待整理目录已恢复正常",
		fmt.Sprintf("待整理目录无停留超过 %s 的条目", threshold))
}

// raiseAlert 上报 warning 告警（BR-7.5 静默故障；Alerter 为 nil 时静默跳过）。
func (s *Service) raiseAlert(ctx context.Context, key, title, detail string) {
	if s.cfg.Alerter == nil {
		return
	}
	if _, err := s.cfg.Alerter.Raise(ctx, health.Alert{
		Level: health.LevelWarning, Key: key, Title: title, Detail: detail,
	}); err != nil {
		log.Printf("organize: 落告警失败（%s）: %v", key, err)
	}
}

// resolveAlert 解除告警（BR-7.5 恢复）。
func (s *Service) resolveAlert(ctx context.Context, key, title, detail string) {
	if s.cfg.Alerter == nil {
		return
	}
	if _, err := s.cfg.Alerter.Resolve(ctx, key, title, detail); err != nil {
		log.Printf("organize: 解除告警失败（%s）: %v", key, err)
	}
}

// ScanLoop 周期扫描待整理目录（默认 10 分钟，BR-3 §1 兜底触发）。
// 主触发为 BR-2 转存完成事件经 TriggerScan 唤醒；每轮都做冷却短路（Blocked 时不扫）。
func (s *Service) ScanLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	_, _ = s.Scan(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = s.Scan(ctx)
		case <-s.trigger:
			_, _ = s.Scan(ctx)
		}
	}
}

// ---------- 分类规则（DB 持久化 + 缓存） ----------

// currentRules 返回当前生效的分类规则：优先 DB 中的规则表；DB 为空时播种 cfg.Rules（默认 DefaultRules）。
func (s *Service) currentRules(ctx context.Context) RuleSet {
	s.mu.RLock()
	if s.rulesLoaded {
		r := s.rules
		s.mu.RUnlock()
		return r
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rulesLoaded {
		return s.rules
	}
	if s.st != nil {
		if recs, err := s.st.ListOrganizeRules(ctx); err == nil && len(recs) > 0 {
			if rs, err := ruleSetFromRecords(recs); err == nil && len(rs.Rules) > 0 {
				s.rules = rs
				s.rulesLoaded = true
				return s.rules
			}
		}
		// 空表：播种默认（或配置传入）规则
		if recs := recordsFromRules(s.cfg.Rules); len(recs) > 0 {
			_ = s.st.ReplaceOrganizeRules(ctx, recs)
		}
	}
	s.rules = s.cfg.Rules
	s.rulesLoaded = true
	return s.rules
}

// Rules 返回当前生效的分类规则表。
func (s *Service) Rules(ctx context.Context) RuleSet {
	return s.currentRules(ctx)
}

// SetRules 校验并持久化分类规则表（全量替换），同时刷新缓存。
func (s *Service) SetRules(ctx context.Context, rs RuleSet) error {
	if err := ValidateRuleSet(rs); err != nil {
		return err
	}
	if s.st != nil {
		if err := s.st.ReplaceOrganizeRules(ctx, recordsFromRules(rs)); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.rules = rs
	s.rulesLoaded = true
	s.mu.Unlock()
	return nil
}

// ReloadRules 丢弃缓存，下次读取重新从 DB 加载。
func (s *Service) ReloadRules() {
	s.mu.Lock()
	s.rulesLoaded = false
	s.mu.Unlock()
}

// ---------- 重匹配（BR-3 §5：输片名或 IMDb ID 重匹配） ----------

// ScoredCandidate 是带分数的匹配候选（界面展示用）。
type ScoredCandidate struct {
	Candidate
	Score float64 `json:"score"`
}

// RematchOptions 是重匹配输入：Query（片名）、IMDbID（tt1234567）、或直接选定 Candidate。
type RematchOptions struct {
	Query     string     `json:"query,omitempty"`
	IMDbID    string     `json:"imdb_id,omitempty"`
	Year      int        `json:"year,omitempty"`
	Kind      string     `json:"kind,omitempty"`
	Candidate *Candidate `json:"candidate,omitempty"`
}

// isIMDbID 判断是否 tt + 数字 形态的 IMDb ID。
func isIMDbID(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if !strings.HasPrefix(s, "tt") || len(s) < 3 {
		return false
	}
	for _, r := range s[2:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Candidates 检索候选并打分排序（界面重匹配候选列表）。
func (s *Service) Candidates(ctx context.Context, opt RematchOptions) ([]ScoredCandidate, error) {
	if s.searcher == nil {
		return nil, errors.New("organize: searcher 未配置")
	}
	q := strings.TrimSpace(opt.Query)
	imdb := strings.TrimSpace(opt.IMDbID)
	var cands []Candidate
	var err error
	switch {
	case imdb != "" || isIMDbID(q):
		if imdb == "" {
			imdb = q
		}
		imdb = strings.ToLower(imdb)
		if im, ok := s.searcher.(IMDBSearcher); ok {
			cands, err = im.SearchByIMDB(ctx, imdb)
		} else {
			cands, err = s.searcher.Search(ctx, imdb, opt.Year, opt.Kind)
		}
	default:
		if q == "" {
			return nil, errors.New("organize: 缺少检索词（query 或 imdb_id）")
		}
		cands, err = s.searcher.Search(ctx, q, opt.Year, opt.Kind)
	}
	if err != nil {
		return nil, err
	}
	parsed := Parsed{Title: q, Year: opt.Year, Kind: opt.Kind}
	if imdb != "" || isIMDbID(q) {
		parsed.Title = "" // IMDb 检索无片名可比，只按年份与外部相关度排序
	}
	out := make([]ScoredCandidate, 0, len(cands))
	for _, c := range cands {
		out = append(out, ScoredCandidate{Candidate: c, Score: scoreCandidateW(c, parsed, s.cfg.Weights)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out, nil
}

// Rematch 对未识别条目重匹配：用新候选走完整整理流程；成功后把 unmatched_item 标记 resolved。
// 文件当前位置按未识别分支约定为 <未识别>/<file_name>。
func (s *Service) Rematch(ctx context.Context, unmatchedID int64, opt RematchOptions) (Result, error) {
	if s.st == nil {
		return Result{}, errors.New("organize: store 未配置")
	}
	u, err := s.st.GetUnmatchedItem(ctx, unmatchedID)
	if err != nil {
		return Result{}, err
	}
	var parsed Parsed
	if strings.TrimSpace(u.ParsedJSON) != "" {
		_ = json.Unmarshal([]byte(u.ParsedJSON), &parsed)
	}
	var best Candidate
	if opt.Candidate != nil {
		best = *opt.Candidate
	} else {
		o := opt
		if strings.TrimSpace(o.Query) == "" && strings.TrimSpace(o.IMDbID) == "" {
			o.Query = parsed.Title
			if o.Year == 0 {
				o.Year = parsed.Year
			}
			if o.Kind == "" {
				o.Kind = parsed.Kind
			}
		}
		scs, err := s.Candidates(ctx, o)
		if err != nil {
			return Result{}, err
		}
		if len(scs) == 0 {
			return Result{}, errors.New("organize: 未找到匹配候选")
		}
		imdbMode := strings.TrimSpace(o.IMDbID) != "" || isIMDbID(o.Query)
		if !imdbMode && scs[0].Score < s.cfg.Threshold {
			return Result{}, fmt.Errorf("organize: 候选低于阈值 (best=%.2f < %.2f)", scs[0].Score, s.cfg.Threshold)
		}
		best = scs[0].Candidate
	}
	if best.Kind == "" {
		if parsed.Kind != "" {
			best.Kind = parsed.Kind
		} else {
			best.Kind = KindMovie
		}
	}
	fileName := strings.TrimSpace(u.FileName)
	if fileName == "" {
		fileName = path.Base(strings.ReplaceAll(u.SrcPath, "\\", "/"))
	}
	srcPath := path.Join(UnmatchedDir, fileName)

	res, err := s.organize(ctx, u.MediaItemID, srcPath, &best)
	if err != nil {
		return res, err
	}
	if res.State == StateDone {
		_ = s.st.ResolveUnmatchedItem(ctx, unmatchedID)
	}
	return res, nil
}

// ---------- 概览（BR-3 §7：待整理 / 未识别 / 已整理 三处条目数与最近条目） ----------

// Overview 是整理与分类的总览快照。
type Overview struct {
	InboxDir        string                `json:"inbox_dir"`
	PendingCount    int                   `json:"pending_count"`
	Pending         []InboxEntry          `json:"pending"`
	UnmatchedCount  int                   `json:"unmatched_count"`
	Unmatched       []store.UnmatchedItem `json:"unmatched"`
	OrganizedCount  int                   `json:"organized_count"`
	OrganizedRecent []store.OrganizeTask  `json:"organized_recent"`
	RecentTasks     []store.OrganizeTask  `json:"recent_tasks"`
	TaskCounts      map[string]int        `json:"task_counts"`
	StateCounts     map[string]int        `json:"state_counts"`
	OnlyDeclared    []string              `json:"only_declared"`
	OnlyActual      []string              `json:"only_actual"`
	RulesCount      int                   `json:"rules_count"`
	Threshold       float64               `json:"threshold"`
}

// Overview 汇总待整理、未识别、已整理（BR-3 §7）与分类规则对照（BR-3 §6）。
func (s *Service) Overview(ctx context.Context) (Overview, error) {
	pending, err := s.listInbox(ctx)
	if err != nil {
		return Overview{}, err
	}
	return s.overviewFromInbox(ctx, pending), nil
}

// OverviewForPage 专供 SSR 首屏：快列举（默认 ≤2.5s）直接实时返回并更新缓存；
// 慢网盘超时则立即返回最近缓存并触发单飞后台刷新，绝不把页面卡 10 秒以上。
func (s *Service) OverviewForPage(ctx context.Context) (ov Overview, inboxNote string, autoRefresh bool, err error) {
	timeout := s.pageInboxSyncTimeout
	if timeout <= 0 {
		timeout = 800 * time.Millisecond
	}

	s.inboxCacheMu.Lock()
	cacheFresh := s.inboxCacheReady && time.Since(s.inboxCacheAt) < 10*time.Second
	cached := append([]InboxEntry(nil), s.inboxCache...)
	cacheAt := s.inboxCacheAt
	cacheReady := s.inboxCacheReady
	s.inboxCacheMu.Unlock()

	if cacheFresh {
		return s.overviewFromInbox(ctx, cached), "", false, nil
	}

	lctx, cancel := context.WithTimeout(ctx, timeout)
	pending, lerr := s.listInbox(lctx)
	cancel()
	if lerr == nil {
		s.setInboxCache(pending)
		return s.overviewFromInbox(ctx, pending), "", false, nil
	}

	// 慢源/超时：返回缓存并后台单飞刷新（不受当前请求断开影响）。
	s.kickBackgroundInboxRefresh()
	if cacheReady {
		note := fmt.Sprintf("实时拉取网盘待整理目录超过 %d 秒，先展示上次缓存（更新于 %s），后台刷新完成后页面自动更新。",
			int(timeout.Round(time.Second).Seconds()), cacheAt.Local().Format("15:04:05"))
		return s.overviewFromInbox(ctx, cached), note, true, nil
	}
	note := "正在后台读取网盘待整理目录（约需数秒），下方统计与未识别列表来自本地数据库；读取完成后页面会自动更新。"
	return s.overviewFromInbox(ctx, []InboxEntry{}), note, true, nil
}

func (s *Service) setInboxCache(entries []InboxEntry) {
	cp := append([]InboxEntry(nil), entries...)
	s.inboxCacheMu.Lock()
	s.inboxCache = cp
	s.inboxCacheAt = time.Now()
	s.inboxCacheReady = true
	s.inboxCacheGen++
	s.inboxCacheMu.Unlock()
}

func (s *Service) kickBackgroundInboxRefresh() {
	s.inboxCacheMu.Lock()
	if s.inboxRefreshing {
		s.inboxCacheMu.Unlock()
		return
	}
	s.inboxRefreshing = true
	gen := s.inboxCacheGen
	s.inboxCacheMu.Unlock()

	// 慢网盘 115 目录可能因多子目录限速递归耗时十几秒到数十秒，后台预算给足 90s，不占用页面渲染。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		pending, err := s.listInbox(ctx)
		s.inboxCacheMu.Lock()
		defer s.inboxCacheMu.Unlock()
		s.inboxRefreshing = false
		// 若期间发生过 Scan 更新了缓存代次，丢弃这次过期结果。
		if err == nil && s.inboxCacheGen == gen {
			s.inboxCache = append([]InboxEntry(nil), pending...)
			s.inboxCacheAt = time.Now()
			s.inboxCacheReady = true
		}
	}()
}

func (s *Service) overviewFromInbox(ctx context.Context, pending []InboxEntry) Overview {
	ov := Overview{
		InboxDir:        s.cfg.InboxDir,
		Pending:         []InboxEntry{},
		Unmatched:       []store.UnmatchedItem{},
		RecentTasks:     []store.OrganizeTask{},
		OrganizedRecent: []store.OrganizeTask{},
		TaskCounts:      map[string]int{},
		StateCounts:     map[string]int{},
		Threshold:       s.cfg.Threshold,
	}
	ov.RulesCount = len(s.currentRules(ctx).Rules)

	if pending == nil {
		pending = []InboxEntry{}
	}
	ov.Pending = pending
	ov.PendingCount = len(pending)

	if s.st != nil {
		if n, err := s.st.CountUnmatchedOpen(ctx); err == nil {
			ov.UnmatchedCount = n
		}
		if items, err := s.st.ListUnmatchedItems(ctx, true, 20); err == nil && items != nil {
			ov.Unmatched = items
		}
		if sc, err := s.st.CountMediaItemsByState(ctx); err == nil && sc != nil {
			ov.StateCounts = sc
			ov.OrganizedCount = sc["已整理"]
		}
		if tc, err := s.st.CountOrganizeTasksByState(ctx); err == nil && tc != nil {
			ov.TaskCounts = tc
		}
		if tasks, err := s.st.ListOrganizeTasks(ctx, 20); err == nil && tasks != nil {
			ov.RecentTasks = tasks
			for _, t := range tasks {
				if t.State == StateDone {
					ov.OrganizedRecent = append(ov.OrganizedRecent, t)
				}
			}
		}
		if od, oa, err := s.CategoryCompare(ctx); err == nil {
			if od != nil {
				ov.OnlyDeclared = od
			} else {
				ov.OnlyDeclared = []string{}
			}
			if oa != nil {
				ov.OnlyActual = oa
			} else {
				ov.OnlyActual = []string{}
			}
		}
	}
	return ov
}
