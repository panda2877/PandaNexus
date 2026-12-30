package metadata

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/store"
)

const (
	StateDone             = "done"
	StateMissing          = "missing"
	StateFailed           = "failed"
	StateSuspendedNetwork = "suspended_network"
)

// Config 是刮削服务配置。
type Config struct {
	Root string
	Now  func() time.Time
	// RefreshEmby 在成功落盘后触发 Emby 库刷新（BR-4.2：元数据要能被 Emby 读到）。
	// INV-1 已关闭 Emby 实时监视器，Emby 不会自己发现新写的 nfo/图片，故需显式触发。
	// 为 nil 时不触发。
	RefreshEmby func(ctx context.Context) error
}

// Request 是一次刮削请求。
type Request struct {
	MediaItemID int64
	TMDBID      int64
	Kind        string // movie | series
	DirRel      string // 条目根目录（相对媒体库根；与 .strm 同目录结构）
	EpisodeDir  string // 分集 nfo 目录（剧集 Season 目录，可空）
	Season      int
	Episode     int
	Locked      map[string]string // 临时覆盖（与 DB 中已锁定字段合并，DB 优先）
}

func (r Request) key() string {
	return fmt.Sprintf("%d|%d|%s|%s|%d|%d", r.MediaItemID, r.TMDBID, r.Kind, r.DirRel, r.Season, r.Episode)
}

// Result 是一次刮削的结果。
type Result struct {
	TaskID    int64
	State     string
	Reason    string
	Lang      string
	Written   []string
	Skipped   []string
	Alerted   bool // 本次调用触发了一次「出网不可达」告警（只告警一次）
	ElapsedMS int64
}

// Overview 是 BR-4 的统计视图（界面与 REST API 共用）。
type Overview struct {
	Enabled      bool    `json:"enabled"`
	Suspended    bool    `json:"suspended"`
	QueueLen     int     `json:"queue_len"`
	TotalItems   int     `json:"total_items"`
	Organized    int     `json:"organized_items"`
	ScrapedItems int     `json:"scraped_items"`
	MissingCount int     `json:"missing_count"`
	LockedFields int     `json:"locked_fields"`
	TotalScrapes int     `json:"total_scrapes"`
	Hits         int     `json:"hits"`
	HitRate      float64 `json:"hit_rate"` // BR-A4：已整理条目中成功写入元数据的比例
	AvgElapsedMS int64   `json:"avg_elapsed_ms"`
	Source       string  `json:"source"`
	// StateCounts 是媒体条目按状态的分布（展示用）。
	StateCounts map[string]int `json:"state_counts,omitempty"`
	// MissingByKind 是缺失元数据按类型的分布（BR-4.4：区分「源断供」与「网络故障」）。
	MissingByKind map[string]int `json:"missing_by_kind,omitempty"`
	// WriteHits / WriteMisses 是写盘指纹统计：hits = 零读盘跳过（同一部剧的多个分集
	// 不再重复读盘比对剧集级文件），misses = 需要读盘比对（首次写、内容变化、磁盘被外部改动）。
	WriteHits   int `json:"write_hits"`
	WriteMisses int `json:"write_misses"`
}

// Service 是刮削服务（BR-4）：串行队列 + 挂起/恢复 + 缺失标记 + 字段级锁定。
type Service struct {
	st      *store.Store
	scraper Scraper
	prober  Prober
	cfg     Config
	// recover 是出网不可达时的自愈钩子（如切换代理节点）；返回 true 表示已恢复，可重试一次。
	recover func(ctx context.Context) bool
	// onScraped 是「刮削落定 → 入库」的钩子（W-13 入库自动化）；为 nil 时不触发。
	onScraped func(ctx context.Context, mediaItemID int64) error

	mu        sync.Mutex
	suspended bool
	alerted   bool
	queue     []Request
	trigger   chan struct{}

	// fingerprints 是写盘指纹缓存（BR-4：剧集级图片按剧聚合写一次）。
	// 同一剧的多个分集不再把剧集根目录的 nfo/海报/剧照/logo/演员头像反复读盘比对。
	fingerprints *FingerprintCache
}

// NewService 构造刮削服务。
func NewService(st *store.Store, scraper Scraper, cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{st: st, scraper: scraper, cfg: cfg, trigger: make(chan struct{}, 1), fingerprints: NewFingerprintCache()}
}

// FingerprintStats 返回写盘指纹缓存的统计：命中（零读盘跳过）与未命中（需要读盘比对）次数。
// 用于观测「剧集级文件是否真的按剧聚合只写一次」。
func (s *Service) FingerprintStats() (hits, misses int) {
	if s == nil {
		return 0, 0
	}
	return s.fingerprints.Stats()
}

// SetProber 设置出网探测实现（用于挂起后的自动恢复探测）。
func (s *Service) SetProber(p Prober) {
	s.mu.Lock()
	s.prober = p
	s.mu.Unlock()
}

// SetRecover 设置出网自愈钩子（BR-4 §5：出网不可达时先自愈再重试，而不是直接挂起）。
func (s *Service) SetRecover(fn func(ctx context.Context) bool) {
	s.mu.Lock()
	s.recover = fn
	s.mu.Unlock()
}

// SetRefreshEmby 设置「落盘后通知 Emby 刷新库」的钩子（BR-4.2）。
func (s *Service) SetRefreshEmby(fn func(ctx context.Context) error) {
	s.mu.Lock()
	s.cfg.RefreshEmby = fn
	s.mu.Unlock()
}

// SetOnScraped 设置「刮削落定 → 入库」的钩子（W-13 入库自动化）。
// 触发时机：刮削任务落为 done 或 missing 之后（条目已推进到「已刮削」）。
// failed / suspended_network 不触发——断供时不入库，条目保持「已刮削」等待重试。
// 钩子返回错误只记日志，不阻塞刮削链、不改刮削任务状态。为 nil 时不触发。
func (s *Service) SetOnScraped(fn func(ctx context.Context, mediaItemID int64) error) {
	s.mu.Lock()
	s.onScraped = fn
	s.mu.Unlock()
}

// Suspended 报告刮削队列是否处于挂起状态。
func (s *Service) Suspended() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.suspended
}

// Queue 返回当前挂起队列的副本。
func (s *Service) Queue() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.queue))
	copy(out, s.queue)
	return out
}

// Enqueue 入队一个待刮削条目（幂等：同一条目不重复入队）并唤醒 worker。
func (s *Service) Enqueue(req Request) {
	if req.TMDBID <= 0 || strings.TrimSpace(req.DirRel) == "" {
		return
	}
	s.mu.Lock()
	dup := false
	for _, q := range s.queue {
		if q.key() == req.key() {
			dup = true
			break
		}
	}
	if !dup {
		s.queue = append(s.queue, req)
	}
	s.mu.Unlock()
	if dup {
		return
	}
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

func (s *Service) push(req Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.queue {
		if q.key() == req.key() {
			return
		}
	}
	s.queue = append(s.queue, req)
}

func (s *Service) pop() (Request, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return Request{}, false
	}
	req := s.queue[0]
	s.queue = s.queue[1:]
	return req, true
}

// Loop 常驻刮削 worker：串行消费队列；出网不可达时整队挂起，恢复后自动续跑（BR-4 §4/§5）。
func (s *Service) Loop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.trigger:
		case <-ticker.C:
		}
		s.drain(ctx)
	}
}

func (s *Service) drain(ctx context.Context) {
	if s.Suspended() {
		if !s.tryRecover(ctx) {
			return // 仍不可达：保持挂起，等下一轮再探
		}
	}
	for {
		req, ok := s.pop()
		if !ok {
			return
		}
		res, err := s.Scrape(ctx, req)
		if err != nil {
			log.Printf("metadata: 刮削失败 item=%d: %v", req.MediaItemID, err)
			s.push(req)
			return
		}
		if res.State == StateSuspendedNetwork {
			return // Scrape 已把该条目放回队列
		}
	}
}

// tryRecover 探测出网是否恢复；恢复则解除挂起（BR-4 §5「恢复后自动续跑」）。
func (s *Service) tryRecover(ctx context.Context) bool {
	s.mu.Lock()
	prober := s.prober
	s.mu.Unlock()
	if prober == nil {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := prober.Probe(pctx); err != nil {
		return false
	}
	s.mu.Lock()
	s.suspended = false
	s.alerted = false
	s.mu.Unlock()
	log.Printf("metadata: 出网恢复，刮削队列自动续跑")
	return true
}

// Scrape 刮削单个条目：成功写本地元数据并推进状态；未命中/失败落 metadata_missing；
// 出网不可达则挂起整个队列（告警一次），不写任何文件。
func (s *Service) Scrape(ctx context.Context, req Request) (Result, error) {
	start := s.cfg.Now()
	taskID, err := s.st.InsertMetadataTask(ctx, store.MetadataTask{
		MediaItemID: req.MediaItemID, TMDBID: req.TMDBID, Kind: req.Kind, State: "pending",
	})
	if err != nil {
		return Result{}, err
	}
	if s.Suspended() {
		// 队列挂起中：先当场试一次恢复（探活/换节点），能恢复就立刻续跑，
		// 而不是让用户干等下一轮周期（BR-4 §5「恢复后自动续跑」）。
		s.mu.Lock()
		recover := s.recover
		s.mu.Unlock()
		if recover != nil && recover(ctx) {
			s.mu.Lock()
			s.suspended = false
			s.alerted = false
			s.mu.Unlock()
			log.Printf("metadata: 出网已恢复，刮削队列当场续跑")
		} else {
			s.push(req)
			res := Result{TaskID: taskID, State: StateSuspendedNetwork, Reason: "已挂起：等待出网恢复", Lang: LangZhCN}
			res.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
			return res, s.st.UpdateMetadataTask(ctx, store.MetadataTask{
				ID: taskID, Lang: LangZhCN, State: StateSuspendedNetwork, Reason: res.Reason, ElapsedMS: res.ElapsedMS,
			})
		}
	}
	return s.run(ctx, req, taskID, start)
}

func (s *Service) run(ctx context.Context, req Request, taskID int64, start time.Time) (Result, error) {
	res := Result{TaskID: taskID}
	endpoint := scrapeEndpoint(req)
	finish := func(state, reason, lang string) (Result, error) {
		res.State = state
		res.Reason = reason
		res.Lang = lang
		res.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
		return res, s.st.UpdateMetadataTask(ctx, store.MetadataTask{
			ID: taskID, Lang: lang, State: state, Reason: reason, ElapsedMS: res.ElapsedMS,
		})
	}

	q := Query{
		TMDBID: req.TMDBID, Kind: req.Kind, Season: req.Season, Episode: req.Episode, Lang: LangZhCN,
	}
	card, lang, err := fetchCard(ctx, s.scraper, q)
	// 出网不可达：先尝试自愈（换代理节点等），成功则重试一次；仍失败才挂起队列（BR-4 §5）。
	if err != nil && errors.Is(err, ErrNetwork) {
		s.mu.Lock()
		recover := s.recover
		s.mu.Unlock()
		if recover != nil && recover(ctx) {
			card, lang, err = fetchCard(ctx, s.scraper, q)
		}
	}
	if err != nil {
		elapsed := s.cfg.Now().Sub(start).Milliseconds()
		if errors.Is(err, ErrNetwork) {
			// 出网不可达：挂起整个队列 + 只告警一次；不写任何文件（BR-4 §5）
			s.suspend(req)
			_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, endpoint, LangZhCN, false, elapsed)
			res.Alerted = s.alertedOnce()
			return finish(StateSuspendedNetwork, "出网不可达: "+err.Error(), LangZhCN)
		}
		// 取数失败（网络/上游异常）→ fetch_error：这类缺失不等于源断供（BR-4.4）
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "fetch_error: "+err.Error(), store.MissingKindFetchError)
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, endpoint, LangZhCN, false, elapsed)
		// failed 不触发入库钩子：条目保持「已刮削」，等重试成功再入库（W-13）。
		_ = s.advanceScraped(ctx, req.MediaItemID)
		return finish(StateFailed, err.Error(), LangZhCN)
	}

	// 未命中：不出文件，记 metadata_missing（kind=not_found，源真断供），仍算「已刮削」（BR-4 §9）
	if strings.TrimSpace(card.Title) == "" {
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "tmdb_not_found", store.MissingKindNotFound)
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, endpoint, lang, false, s.cfg.Now().Sub(start).Milliseconds())
		scraped := s.advanceScraped(ctx, req.MediaItemID)
		out, ferr := finish(StateMissing, "tmdb 未命中", lang)
		// 刮削结论落定（missing）→ 入库钩子（W-13）：条目已是「已刮削」，入库后 Emby 才看得见。
		if scraped && ferr == nil {
			s.notifyScraped(ctx, req.MediaItemID)
		}
		return out, ferr
	}

	// 字段级锁定：DB 中已锁定字段 + 本次传入
	locked := map[string]string{}
	if req.MediaItemID > 0 {
		if m, lerr := s.st.ListLockedFields(ctx, req.MediaItemID); lerr == nil {
			for k, v := range m {
				locked[k] = v
			}
		}
	}
	for k, v := range req.Locked {
		if _, exists := locked[k]; !exists {
			locked[k] = v
		}
	}
	if card.Kind == "" {
		card.Kind = req.Kind
	}
	if card.Kind == "series" || req.Kind == "series" {
		if card.Kind == "" {
			card.Kind = "series"
		}
		if req.Season > 0 {
			card.Season = req.Season
		}
		if req.Episode > 0 {
			card.Episode = req.Episode
		}
	}

	wres, werr := WriteWithCache(s.cfg.Root, req.DirRel, req.EpisodeDir, card, locked, s.fingerprints)
	if werr != nil {
		// 落盘失败 → write_error：元数据拿到了但没写下去，与源断供是两回事（BR-4.4）
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "write_error: "+werr.Error(), store.MissingKindWriteError)
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, endpoint, lang, false, s.cfg.Now().Sub(start).Milliseconds())
		// 写盘失败同样不触发入库钩子：.strm 没写出来，入库没有意义。
		_ = s.advanceScraped(ctx, req.MediaItemID)
		return finish(StateFailed, werr.Error(), lang)
	}
	res.Written = wres.Written
	res.Skipped = wres.Skipped
	_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, endpoint, lang, true, s.cfg.Now().Sub(start).Milliseconds())
	// 刮削成功 → 该条目的「缺失元数据」记录作废（BR-4.4：缺失标记只反映当前事实）。
	_ = s.st.ClearMetadataMissing(ctx, req.MediaItemID)
	scraped := s.advanceScraped(ctx, req.MediaItemID)
	out, ferr := finish(StateDone, "", lang)
	// 刮削结论落定 → 入库钩子（W-13：写 .strm + 落 strm_link + 推进「已入库」）。
	// 必须排在 Emby 刷新之前：否则 Emby 扫库时 .strm 还没落盘，新入库的条目要等下一轮才可见。
	if scraped && ferr == nil {
		s.notifyScraped(ctx, req.MediaItemID)
	}
	// 落盘成功 → 通知 Emby 刷新库（否则新 nfo/图片要等手动扫描才可见）。
	if s.cfg.RefreshEmby != nil {
		if rerr := s.cfg.RefreshEmby(ctx); rerr != nil {
			log.Printf("metadata: 刮削成功但触发 Emby 库刷新失败（不影响已落盘的文件）: %v", rerr)
		}
	}
	return out, ferr
}

// suspend 挂起刮削队列（出网不可达）。
func (s *Service) suspend(req Request) {
	s.mu.Lock()
	s.suspended = true
	s.mu.Unlock()
	s.push(req)
}

// alertedOnce 返回本次是否是「首次」告警（挂起期间只告警一次，BR-4 §5）。
func (s *Service) alertedOnce() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alerted {
		return false
	}
	s.alerted = true
	log.Printf("metadata: 刮削出网不可达，队列已挂起（告警一次；恢复后自动续跑）")
	return true
}

// Resume 在出网恢复后自动续跑挂起队列（BR-4 §5）。
// 返回本次成功处理的条目数；仍不可达则保持挂起。
func (s *Service) Resume(ctx context.Context) (int, error) {
	s.mu.Lock()
	if !s.suspended {
		s.mu.Unlock()
		return 0, nil
	}
	s.mu.Unlock()
	pending := s.Queue()
	s.mu.Lock()
	s.queue = nil
	s.mu.Unlock()
	processed := 0
	for i, req := range pending {
		start := s.cfg.Now()
		taskID, err := s.st.InsertMetadataTask(ctx, store.MetadataTask{
			MediaItemID: req.MediaItemID, TMDBID: req.TMDBID, Kind: req.Kind, State: "pending",
		})
		if err != nil {
			s.mu.Lock()
			s.queue = append([]Request{req}, pending[i+1:]...)
			s.suspended = true
			s.mu.Unlock()
			return processed, err
		}
		s.mu.Lock()
		s.suspended = false // 允许 run 重新判断
		s.mu.Unlock()
		res, err := s.run(ctx, req, taskID, start)
		if err != nil {
			s.mu.Lock()
			s.queue = append([]Request{req}, pending[i+1:]...)
			s.suspended = true
			s.mu.Unlock()
			return processed, err
		}
		if res.State == StateSuspendedNetwork {
			// run 已把 req 重新入队；补上剩余
			s.mu.Lock()
			s.queue = append(s.queue, pending[i+1:]...)
			s.suspended = true
			s.mu.Unlock()
			return processed, nil
		}
		processed++
	}
	// 队列清空 → 完全恢复（下次故障重新告警）
	s.mu.Lock()
	s.suspended = false
	s.alerted = false
	s.mu.Unlock()
	return processed, nil
}

// advanceScraped 推进条目状态：已整理 → 已刮削（BR-4 §9 与主干状态机）。
// 未到「已整理」的条目不强行跳级（状态机只允许逐级单向推进）。
// 返回条目当前是否处于「已刮削」（本来就是「已刮削」也算 true）——入库钩子据此决定要不要触发。
func (s *Service) advanceScraped(ctx context.Context, mediaItemID int64) bool {
	if mediaItemID <= 0 {
		return false
	}
	mi, err := s.st.GetMediaItem(ctx, mediaItemID)
	if err != nil {
		return false
	}
	switch mi.State {
	case "已刮削":
		return true
	case "已整理":
		if err := s.st.UpdateMediaItemState(ctx, mediaItemID, "已刮削", ""); err != nil {
			return false
		}
		return true
	}
	return false
}

// notifyScraped 通知「刮削已落定」钩子（入库自动化）。
// 入库是刮削的下游：钩子失败只记日志，不把刮削结论改回去（任务状态已在 finish 里落库）。
func (s *Service) notifyScraped(ctx context.Context, mediaItemID int64) {
	s.mu.Lock()
	fn := s.onScraped
	s.mu.Unlock()
	if fn == nil || mediaItemID <= 0 {
		return
	}
	if err := fn(ctx, mediaItemID); err != nil {
		log.Printf("metadata: 刮削落定后的入库钩子失败 item=%d: %v", mediaItemID, err)
	}
}

// Overview 汇总 BR-4 统计（命中率为 BR-A4 口径：已进入刮削阶段的条目中成功写入元数据的比例）。
func (s *Service) Overview(ctx context.Context) (Overview, error) {
	ov := Overview{Enabled: true, Source: "tmdb", QueueLen: len(s.Queue()), Suspended: s.Suspended()}
	ov.WriteHits, ov.WriteMisses = s.FingerprintStats()
	if s.st == nil {
		return ov, nil
	}
	byState, err := s.st.CountMediaItemsByState(ctx)
	if err != nil {
		return ov, err
	}
	ov.StateCounts = byState
	for _, n := range byState {
		ov.TotalItems += n
	}
	// 分母：已进入刮削阶段的条目（已整理 + 已刮削 + 已入库）。
	if n, err := s.st.CountMediaItemsInStates(ctx, "已整理", "已刮削", "已入库"); err == nil {
		ov.Organized = n
	}
	// 分子：最新一次刮削成功的条目数。
	if n, err := s.st.ScrapeOutcome(ctx); err == nil {
		ov.ScrapedItems = n
	}
	if ov.Organized > 0 {
		ov.HitRate = float64(ov.ScrapedItems) / float64(ov.Organized)
	}
	if n, err := s.st.CountMetadataMissing(ctx); err == nil {
		ov.MissingCount = n
	}
	// 缺失按类型分布（BR-4.4）：页面据此区分「源断供」与「网络故障导致的缺失」。
	if counts, err := s.st.MissingKindCounts(ctx); err == nil {
		ov.MissingByKind = counts
	}
	if n, err := s.st.CountLockedFields(ctx); err == nil {
		ov.LockedFields = n
	}
	total, hits, avg, err := s.st.ScrapeSummary(ctx)
	if err == nil {
		ov.TotalScrapes = total
		ov.Hits = hits
		ov.AvgElapsedMS = avg
	}
	return ov, nil
}

// scrapeEndpoint 生成命中来源记录里的 endpoint 字段（BR-4 §8）。
func scrapeEndpoint(req Request) string {
	kind := req.Kind
	if kind != "series" && kind != "tv" {
		kind = "movie"
	}
	if req.Season > 0 && req.Episode > 0 {
		return fmt.Sprintf("%s/%d/season/%d/episode/%d", kind, req.TMDBID, req.Season, req.Episode)
	}
	return fmt.Sprintf("%s/%d", kind, req.TMDBID)
}
