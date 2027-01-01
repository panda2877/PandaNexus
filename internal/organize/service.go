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
	"strings"
	"sync"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// Weights 是匹配候选打分权重（BR-3 §3 / I-1，可配置）。
// 分数 = 标题分（Exact / Contains / Other）+ 年份分（YearMatch / YearMismatch）+ 外部相关度 Score。
type Weights struct {
	Exact        float64 `json:"exact" yaml:"exact"`
	Contains     float64 `json:"contains" yaml:"contains"`
	Other        float64 `json:"other" yaml:"other"`
	YearMatch    float64 `json:"year_match" yaml:"year_match"`
	YearMismatch float64 `json:"year_mismatch" yaml:"year_mismatch"`
}

// DefaultWeights 返回 U-6 定稿的缺省打分权重（BR-3 分类规则 §4）。
// contains 0.45 < 默认阈值 0.5；year_mismatch 仅对 movie 生效；外部 Score 封顶 0.3。
func DefaultWeights() Weights {
	return Weights{Exact: 1.0, Contains: 0.45, Other: 0.2, YearMatch: 0.2, YearMismatch: -0.6}
}

// 整理任务状态机（BR-3 §7）
const (
	StatePending   = "pending"
	StateParsing   = "parsing"
	StateMatching  = "matching"
	StateMoving    = "moving"
	StateDone      = "done"
	StateUnmatched = "unmatched"
	StateFailed    = "failed"
)

// 未识别目录（BR-3 §5）
const UnmatchedDir = "未识别"

// Candidate 是 TMDB（或假数据）匹配候选。
type Candidate struct {
	TMDBID        int64    `json:"tmdb_id"`
	Kind          string   `json:"kind"`
	Title         string   `json:"title"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Year          int      `json:"year"`
	Language      string   `json:"language,omitempty"`
	Country       string   `json:"country,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	Overview      string   `json:"overview,omitempty"`
	Score         float64  `json:"score"` // 外部相关度（可选）
}

// Searcher 是匹配检索接口：真实实现走 BR-4 的 TMDB 搜索，本地测试用假实现。
type Searcher interface {
	Search(ctx context.Context, query string, year int, kind string) ([]Candidate, error)
}

// Detailer 是可选详情接口：父栏目绑定已知 TMDB ID 时补全语种/类型等元数据。
type Detailer interface {
	Detail(ctx context.Context, tmdbID int64, kind string) (Candidate, error)
}

// Episode 是 TMDB 剧集分集信息（用于集名/air_date 定位集号）。
type Episode struct {
	Number  int    `json:"episode_number"`
	Name    string `json:"name"`
	AirDate string `json:"air_date"`
}

// EpisodeLister 是可选集列表接口：TMDB 剧集按季拉取分集，用于集名/日期匹配。
type EpisodeLister interface {
	ListEpisodes(ctx context.Context, tmdbID int64, season int) ([]Episode, error)
}

// SeriesBinding 是父栏目绑定：inbox 子目录/季目录 → 已知 TMDB 剧集（BR-3 分类规则 §2.4）。
type SeriesBinding struct {
	Path     string   `json:"path" yaml:"path"`         // 相对 inbox_dir 的目录，如 "S02" 或 "S02/天残岭"
	TMDBID   int64    `json:"tmdb_id" yaml:"tmdb_id"`   // TMDB TV ID
	Title    string   `json:"title" yaml:"title"`       // 剧名（目录命名用）
	Year     int      `json:"year" yaml:"year"`         // 首播年（可选）
	Season   int      `json:"season" yaml:"season"`     // 季号兜底（路径无 Sxx 时用，可选）
	Language string   `json:"language" yaml:"language"` // TMDB 原始语言码（可选，详情不可用时分类用）
	Country  string   `json:"country" yaml:"country"`   // 国家码（可选）
	Genres   []string `json:"genres" yaml:"genres"`     // 类型（可选，详情不可用时分类用）
}

// Mover 是移动接口：真实实现走 115 同盘 move，本地测试用 LocalMover。
type Mover interface {
	// Move 把 src 移到 dst。目标已存在时返回 skipped=true 且不覆盖。
	Move(ctx context.Context, src, dst string) (skipped bool, err error)
}

// LocalMover 在本地文件系统实现同盘 mv（P3 本地桩）。
type LocalMover struct{}

func (LocalMover) Move(_ context.Context, src, dst string) (bool, error) {
	if _, err := os.Stat(dst); err == nil {
		return true, nil // 目标已存在：skipped 不覆盖（BR-3 §4 幂等）
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return false, fmt.Errorf("organize: 源不存在 %s: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(src, dst); err != nil {
		return false, fmt.Errorf("organize: 移动失败 %s → %s: %w", src, dst, err)
	}
	if !fi.IsDir() {
		moveAffiliates(filepath.Dir(src), filepath.Base(src), filepath.Dir(dst), filepath.Base(dst))
	}
	return false, nil
}

// Config 是整理服务配置。
type Config struct {
	Root      string  // 媒体库根目录（本地桩为本地目录；真实为盒子上 Emby 库根）
	InboxDir  string  // 待整理目录（相对 Root，默认 "待整理"）
	Rules     RuleSet // 分类规则表（可配置，BR-3 §6；为空时从 DB 加载或播种 DefaultRules）
	Threshold float64 // 匹配阈值（默认 0.5；口径待试）
	Weights   Weights // 候选打分权重（零值用 DefaultWeights）
	// SeriesBindings 是父栏目绑定：inbox 子目录/季目录 → TMDB 剧集；未绑定走原流程。
	SeriesBindings []SeriesBinding
	Now            func() time.Time
	Blocked        func(ctx context.Context) bool // 115 账号风控冷却中 → Scan 短路返回 ErrOrganizeBlocked

	// moverAbsPathPrefix 是传给 mover 的源/目标路径要去掉的本地盘前缀（如 /opt/pandanexus/media）。
	// 仅 115 适配器场景使用：115 内路径是云盘相对路径，不带本地前缀；空 = 不处理（本地桩/本地盘）。
	MoverAbsPathPrefix string
	// OnOrganized 是整理完成事件回调（BR-4 §4 触发：整理完成 → 自动刮削）。
	// 回调内失败不影响整理结果。
	OnOrganized func(ctx context.Context, res Result)
	// StuckThreshold 是「资源卡在待整理」告警阈值（条目在待整理目录停留超过该时长触发 warning），默认 1 小时。
	StuckThreshold time.Duration
	// Alerter 是静默故障告警注入点（BR-7.5）；nil 安全（不告警）。
	Alerter health.Alerter
}

// Service 是整理服务。
type Service struct {
	st       *store.Store
	searcher Searcher
	mover    Mover
	lister   Lister
	cfg      Config

	// moverAbsPathPrefix：Config.MoverAbsPathPrefix 的归一值（去尾 /）；非空时 srcMovePath 剥离该前缀。
	moverAbsPathPrefix string

	trigger chan struct{}

	mu          sync.RWMutex
	rules       RuleSet
	rulesLoaded bool

	stuckMu        sync.Mutex
	inboxFirstSeen map[string]time.Time // 待整理条目首次被扫描看到的时间（BR-7.5 滞留判定）

	// 页面首屏待整理目录短缓存与单飞后台刷新（防止 115 实时列目录 10s+ 阻塞页面 HTML 渲染）。
	inboxCacheMu         sync.Mutex
	inboxCache           []InboxEntry
	inboxCacheAt         time.Time
	inboxCacheReady      bool
	inboxCacheGen        uint64
	inboxRefreshing      bool
	pageInboxSyncTimeout time.Duration // 页面同步列举超时，默认 2.5s（可注入更短值测试）
}

// NewService 构造整理服务；Threshold<=0 用默认 0.5，Rules 为空时首用播种 DefaultRules()。
func NewService(st *store.Store, searcher Searcher, mover Mover, cfg Config) *Service {
	if cfg.Threshold <= 0 {
		cfg.Threshold = 0.5
	}
	if cfg.Weights == (Weights{}) {
		cfg.Weights = DefaultWeights()
	}
	if len(cfg.Rules.Rules) == 0 {
		cfg.Rules = DefaultRules()
	}
	if cfg.InboxDir == "" {
		cfg.InboxDir = "待整理"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.StuckThreshold <= 0 {
		cfg.StuckThreshold = time.Hour
	}
	if mover == nil {
		mover = LocalMover{}
	}
	svc := &Service{st: st, searcher: searcher, mover: mover, cfg: cfg, moverAbsPathPrefix: strings.TrimRight(cfg.MoverAbsPathPrefix, "/"), trigger: make(chan struct{}, 1), inboxFirstSeen: map[string]time.Time{}}
	// BR-7.5：启动加载待整理条目首次出现时间（SQLite 持久化），重启后延续不重计。
	if st != nil {
		lctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		firstSeen, lerr := st.ListInboxFirstSeen(lctx)
		cancel()
		if lerr != nil {
			log.Printf("organize: 加载待整理首见时间失败（本轮起重新计时）: %v", lerr)
		} else if len(firstSeen) > 0 {
			svc.inboxFirstSeen = firstSeen
		}
	}
	return svc
}

// TriggerScan 非阻塞触发一次整理扫描（BR-2 转存完成事件主触发；队列满则丢弃，兜底仍靠 ScanLoop）。
func (s *Service) TriggerScan() {
	if s == nil || s.trigger == nil {
		return
	}
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// Result 是一次整理的结果（业务状态在 State/Reason 中，不靠 error 表达未识别）。
type Result struct {
	TaskID        int64
	MediaItemID   int64
	State         string
	Reason        string
	TargetRelPath string
	TargetAbsPath string
	Category      string
	Parsed        Parsed
	Match         *Candidate
	CandidateCnt  int
	Score         float64
	ElapsedMS     int64
	// StrmRelPath 是与整理目标同路径的 .strm 相对路径（BR-4/BR-5 据此定位元数据与入库目录）。
	StrmRelPath string
}

// Organize 执行一次整理：解析 → 匹配 → 分类 → 移动重命名 → 推进状态。
// 幂等：同一 src_path 已有 done 任务或目标已存在 → skipped，不覆盖、不重复移动。
func (s *Service) Organize(ctx context.Context, mediaItemID int64, srcPath string) (Result, error) {
	return s.organize(ctx, mediaItemID, srcPath, nil)
}

// organize 是 Organize 的内部实现；override 非空时跳过检索与阈值判定（重匹配选定候选）。
func (s *Service) organize(ctx context.Context, mediaItemID int64, srcPath string, override *Candidate) (Result, error) {
	start := s.cfg.Now()
	res := Result{MediaItemID: mediaItemID}

	// 幂等：同一源路径已整理完成 → 直接返回（不重复执行）
	if prev, err := s.st.GetLatestOrganizeTaskBySrc(ctx, srcPath); err == nil && prev.State == StateDone {
		res.TaskID = prev.ID
		res.State = StateDone
		res.Reason = "skipped_existing"
		res.TargetRelPath = prev.TargetPath
		res.TargetAbsPath = filepath.Join(s.cfg.Root, filepath.FromSlash(prev.TargetPath))
		return res, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return res, err
	}

	taskID, err := s.st.InsertOrganizeTask(ctx, store.OrganizeTask{
		MediaItemID: mediaItemID, SrcPath: srcPath, State: StatePending,
	})
	if err != nil {
		return res, err
	}
	res.TaskID = taskID
	task := store.OrganizeTask{ID: taskID, MediaItemID: mediaItemID, SrcPath: srcPath}
	finish := func(state, reason string) {
		task.State = state
		task.Reason = reason
		task.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
		res.State = state
		res.Reason = reason
		res.ElapsedMS = task.ElapsedMS
		_ = s.st.UpdateOrganizeTask(ctx, task)
	}
	unmatched := func(reason string, parsed Parsed) (Result, error) {
		// 1) 进 未识别/ 目录
		base := path.Base(strings.ReplaceAll(srcPath, "\\", "/"))
		srcAbs := s.abs(srcPath)
		dstAbs := filepath.Join(s.cfg.Root, filepath.FromSlash(UnmatchedDir), base)
		skipped, mvErr := s.mover.Move(ctx, s.srcMovePath(srcAbs), s.srcMovePath(dstAbs))
		if mvErr != nil {
			finish(StateFailed, "move_unmatched: "+mvErr.Error())
			return res, nil
		}
		_ = skipped
		// 2) 写 unmatched_item（幂等）
		pj, _ := json.Marshal(parsed)
		if _, err := s.st.InsertUnmatchedItem(ctx, store.UnmatchedItem{
			MediaItemID: mediaItemID, SrcPath: srcPath, FileName: base,
			ParsedJSON: string(pj), Reason: reason,
		}); err != nil {
			return res, err
		}
		task.State = StateUnmatched // 记录状态
		finish(StateUnmatched, reason)
		return res, nil
	}

	// ---- parsing ----
	task.State = StateParsing
	_ = s.st.UpdateOrganizeTask(ctx, task)
	parsed, err := ParseName(srcPath)
	res.Parsed = parsed
	if err != nil {
		return unmatched("parse: "+err.Error(), parsed)
	}

	// ---- matching ----
	var best Candidate
	if binding, ok := s.matchSeriesBinding(srcPath); ok {
		// 父栏目绑定：跳过检索与阈值，直接用绑定的 TMDB 剧集，并按季/集名/播出日定位集号。
		task.State = StateMatching
		_ = s.st.UpdateOrganizeTask(ctx, task)
		parsed.Kind = KindSeries
		if parsed.Season == 0 {
			parsed.Season = binding.Season
		}
		best = s.candidateForBinding(ctx, binding)
		res.CandidateCnt = 1
		res.Score = 1.0
	} else if override != nil {
		task.State = StateMatching
		_ = s.st.UpdateOrganizeTask(ctx, task)
		best = *override
		res.CandidateCnt = 1
		res.Score = 1.0
	} else {
		if s.searcher == nil {
			finish(StateFailed, "searcher 未配置")
			return res, nil
		}
		task.State = StateMatching
		_ = s.st.UpdateOrganizeTask(ctx, task)
		cands, err := s.searcher.Search(ctx, parsed.Title, parsed.Year, parsed.Kind)
		if err != nil {
			finish(StateFailed, "search: "+err.Error())
			return res, nil
		}
		res.CandidateCnt = len(cands)
		if len(cands) == 0 {
			return unmatched("matching: 无候选", parsed)
		}
		var bestScore float64
		best, bestScore = pickCandidateW(cands, parsed, s.cfg.Weights)
		res.Score = bestScore
		if bestScore < s.cfg.Threshold {
			res.Match = &best
			return unmatched(fmt.Sprintf("matching: 候选低于阈值 (best=%.2f < %.2f)", bestScore, s.cfg.Threshold), parsed)
		}
	}
	res.Match = &best
	if best.Kind == "" {
		best.Kind = parsed.Kind
	}
	// 剧集且文件名未带集号（如父栏目绑定的段子名文件）：按 TMDB 集名 / air_date 定位集号。
	if best.Kind == KindSeries && parsed.Episode == 0 {
		if parsed.Season <= 0 {
			parsed.Season = 1
		}
		ep, reason, err := s.resolveEpisode(ctx, best, parsed, srcPath)
		if err != nil {
			finish(StateFailed, "episode_match: "+err.Error())
			return res, nil
		}
		if ep == 0 {
			return unmatched(reason, parsed)
		}
		parsed.Episode = ep
		res.Parsed = parsed
	}

	// ---- 分类 ----
	category, _ := s.currentRules(ctx).Classify(Meta{
		Kind: best.Kind, Language: best.Language, Country: best.Country, Genres: best.Genres, Year: best.Year,
	})
	// 片名优先用匹配到的标题；年份优先匹配年份；季集用解析结果
	title := best.Title
	if title == "" {
		title = parsed.Title
	}
	year := best.Year
	if year == 0 {
		year = parsed.Year
	}
	rel, err := targetRelPath(parsed, best, title, year, category)
	if err != nil {
		finish(StateFailed, "target_path: "+err.Error())
		return res, nil
	}
	res.Category = category
	res.TargetRelPath = rel
	res.TargetAbsPath = filepath.Join(s.cfg.Root, filepath.FromSlash(rel))

	// 推进 media_item：待识别 → 已识别（识别出类型/片名/年份）
	if mediaItemID > 0 {
		if err := s.st.UpdateMediaItemMeta(ctx, mediaItemID, best.Kind, title, year, best.TMDBID, category); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
		if err := s.st.UpdateMediaItemState(ctx, mediaItemID, "已识别", ""); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
	}

	// ---- moving ----
	task.State = StateMoving
	_ = s.st.UpdateOrganizeTask(ctx, task)
	skipped, err := s.mover.Move(ctx, s.srcMovePath(s.abs(srcPath)), s.srcMovePath(res.TargetAbsPath))
	if err != nil {
		if mediaItemID > 0 {
			_ = s.st.UpdateMediaItemState(ctx, mediaItemID, "已识别", "organize_move_failed")
		}
		finish(StateFailed, "move: "+err.Error())
		return res, nil
	}

	// ---- done ----
	task.TargetPath = rel
	task.TMDBID = best.TMDBID
	if srm, serr := StrmRelPath(parsed, best, title, year, category); serr == nil {
		res.StrmRelPath = srm
	}
	if mediaItemID > 0 {
		// 回填 .strm 相对路径：BR-4 定位元数据目录、BR-5 写入 .strm 都用它。
		if res.StrmRelPath != "" {
			_ = s.st.UpdateMediaItemStrmRelPath(ctx, mediaItemID, res.StrmRelPath)
		}
		if err := s.st.UpdateMediaItemState(ctx, mediaItemID, "已整理", ""); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
	}
	if skipped {
		finish(StateDone, "skipped_existing")
	} else {
		finish(StateDone, "")
	}
	// 整理完成事件 → BR-4 自动刮削（BR-4 §4 触发条件）。
	if s.cfg.OnOrganized != nil {
		s.cfg.OnOrganized(ctx, res)
	}
	return res, nil
}

func (s *Service) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.cfg.Root, filepath.FromSlash(p))
}

// srcMovePath 返回传给 mover 的源路径。
// P115 适配器：115 内没有本地盘前缀，传相对待整理目录的原样路径（待整理/S02/xx），
// 由 mover 内部用 inboxCID 快捷解析（service_ext.go SyncLocalInbox 记录的 rel 就是这种形态）。
func (s *Service) srcMovePath(p string) string {
	if s.moverAbsPathPrefix != "" && strings.HasPrefix(p, s.moverAbsPathPrefix+"/") {
		return p[len(s.moverAbsPathPrefix)+1:]
	}
	return p
}

// CompareCategories 对照规则声明与实际产出的二级目录（BR-3 §6）。
func (s *Service) CompareCategories(actual []string) (onlyDeclared, onlyActual []string) {
	return s.cfg.Rules.CompareCategories(actual)
}

// CategoryCompare 对照 DB 中规则表声明与实际媒体条目上出现过的分类（BR-3 §6 对照视图）。
func (s *Service) CategoryCompare(ctx context.Context) (onlyDeclared, onlyActual []string, err error) {
	if s.st == nil {
		return nil, nil, errors.New("organize: store 未配置")
	}
	actual, err := s.st.ListMediaItemCategories(ctx)
	if err != nil {
		return nil, nil, err
	}
	onlyDeclared, onlyActual = s.currentRules(ctx).CompareCategories(actual)
	return onlyDeclared, onlyActual, nil
}

// targetRelPath 生成整理目标相对路径：与 BR-5 的 .strm 路径同构，后缀换回媒体扩展名。
func targetRelPath(parsed Parsed, cand Candidate, title string, year int, category string) (string, error) {
	ext := strings.ToLower(path.Ext(parsed.Raw))
	if ext == "" || nonMediaExt[ext] {
		ext = ".mkv"
	}
	var strmRel string
	var err error
	switch cand.Kind {
	case KindSeries:
		strmRel, err = strm.SeriesEpisodeRelPath(category, title, year, parsed.Season, parsed.Episode, int(cand.TMDBID), parsed.Quality)
	default:
		strmRel, err = strm.MovieRelPath(category, title, year, int(cand.TMDBID), parsed.Quality)
	}
	if err != nil {
		return "", err
	}
	rel := strings.TrimSuffix(strmRel, ".strm") + ext
	return rel, nil
}

// StrmRelPath 返回与整理目标同路径的 .strm 相对路径（供 BR-4 写 nfo/metadata 的目录定位复用）。
func StrmRelPath(parsed Parsed, cand Candidate, title string, year int, category string) (string, error) {
	rel, err := targetRelPath(parsed, cand, title, year, category)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(rel, path.Ext(rel)) + ".strm", nil
}

// PickCandidate 按相关度选出最佳候选并返回分数（供测试与真实实现复用）。
func PickCandidate(cands []Candidate, parsed Parsed) (Candidate, float64) {
	return pickCandidateW(cands, parsed, DefaultWeights())
}

func pickCandidateW(cands []Candidate, parsed Parsed, w Weights) (Candidate, float64) {
	best := cands[0]
	bestScore := -1e9
	for _, c := range cands {
		sc := scoreCandidateW(c, parsed, w)
		if sc > bestScore {
			best, bestScore = c, sc
		}
	}
	return best, bestScore
}

func normalizeTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	repl := strings.NewReplacer(" ", "", "-", "", "_", "", ".", "", ":", "", "：", "", "·", "")
	return repl.Replace(s)
}

func scoreCandidateW(c Candidate, p Parsed, w Weights) float64 {
	if crossKindBlocked(c, p) {
		return -1e9
	}
	score := 0.0
	a, b := normalizeTitle(c.Title), normalizeTitle(p.Title)
	switch {
	case a != "" && a == b:
		score += w.Exact
	case a != "" && b != "" && (strings.Contains(a, b) || strings.Contains(b, a)):
		score += w.Contains
	default:
		score += w.Other
	}
	kind := c.Kind
	if kind == "" {
		kind = p.Kind
	}
	if p.Year > 0 && c.Year > 0 {
		if p.Year == c.Year {
			score += w.YearMatch
		} else if kind == KindMovie {
			// year_mismatch 仅对 movie 生效：剧集文件里的日期是播出日，不能按首播年扣分。
			score += w.YearMismatch
		}
	}
	if c.Score > 0 {
		s := c.Score
		if s > 0.3 {
			s = 0.3
		}
		score += s
	}
	return score
}

// LocalMover 在本地文件系统实现同盘 mv（P3 本地桩）；附属文件（字幕/nfo/图片）随主文件一同移动。
func moveAffiliates(srcDir, srcBase, dstDir, dstBase string) {
	srcStem := strings.TrimSuffix(srcBase, path.Ext(srcBase))
	dstStem := strings.TrimSuffix(dstBase, path.Ext(dstBase))
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == srcBase || !strings.HasPrefix(name, srcStem+".") {
			continue
		}
		ext := strings.ToLower(path.Ext(name))
		if !affiliateExt[ext] {
			continue
		}
		newName := dstStem + strings.TrimPrefix(name, srcStem)
		dst := filepath.Join(dstDir, newName)
		if _, err := os.Stat(dst); err == nil {
			continue // 不覆盖已存在的附属文件
		}
		_ = os.Rename(filepath.Join(srcDir, name), dst)
	}
}

// affiliateExt 是随主文件一同移动的附属文件后缀（BR-3 §4 决策）。
var affiliateExt = map[string]bool{
	".nfo": true, ".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".idx": true,
	".jpg": true, ".jpeg": true, ".png": true, ".txt": true,
}
