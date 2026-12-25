package organize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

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
	TMDBID        int64
	Kind          string
	Title         string
	OriginalTitle string
	Year          int
	Language      string
	Country       string
	Genres        []string
	Overview      string
	Score         float64 // 外部相关度（可选）
}

// Searcher 是匹配检索接口：真实实现走 BR-4 的 TMDB 搜索，本地测试用假实现。
type Searcher interface {
	Search(ctx context.Context, query string, year int, kind string) ([]Candidate, error)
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(src, dst); err != nil {
		return false, fmt.Errorf("organize: 移动失败 %s → %s: %w", src, dst, err)
	}
	return false, nil
}

// Config 是整理服务配置。
type Config struct {
	Root      string  // 媒体库根目录（本地桩为本地目录；真实为盒子上 Emby 库根）
	Rules     RuleSet // 分类规则表（可配置，BR-3 §6）
	Threshold float64 // 匹配阈值（默认 0.5；口径待试）
	Now       func() time.Time
}

// Service 是整理服务。
type Service struct {
	st       *store.Store
	searcher Searcher
	mover    Mover
	cfg      Config
}

// NewService 构造整理服务；Threshold<=0 用默认 0.5，Rules 为空用 DefaultRules()。
func NewService(st *store.Store, searcher Searcher, mover Mover, cfg Config) *Service {
	if cfg.Threshold <= 0 {
		cfg.Threshold = 0.5
	}
	if len(cfg.Rules.Rules) == 0 {
		cfg.Rules = DefaultRules()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if mover == nil {
		mover = LocalMover{}
	}
	return &Service{st: st, searcher: searcher, mover: mover, cfg: cfg}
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
	ElapsedMS     int64
}

// Organize 执行一次整理：解析 → 匹配 → 分类 → 移动重命名 → 推进状态。
// 幂等：同一 src_path 已有 done 任务或目标已存在 → skipped，不覆盖、不重复移动。
func (s *Service) Organize(ctx context.Context, mediaItemID int64, srcPath string) (Result, error) {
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
		skipped, mvErr := s.mover.Move(ctx, srcAbs, dstAbs)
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
	best, bestScore := pickCandidate(cands, parsed)
	res.Match = &best
	if bestScore < s.cfg.Threshold {
		return unmatched(fmt.Sprintf("matching: 候选低于阈值 (best=%.2f < %.2f)", bestScore, s.cfg.Threshold), parsed)
	}
	if best.Kind == "" {
		best.Kind = parsed.Kind
	}

	// ---- 分类 ----
	category, _ := s.cfg.Rules.Classify(Meta{
		Language: best.Language, Country: best.Country, Genres: best.Genres, Year: best.Year,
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
	skipped, err := s.mover.Move(ctx, s.abs(srcPath), res.TargetAbsPath)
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
	if mediaItemID > 0 {
		if err := s.st.UpdateMediaItemState(ctx, mediaItemID, "已整理", ""); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
	}
	if skipped {
		finish(StateDone, "skipped_existing")
	} else {
		finish(StateDone, "")
	}
	return res, nil
}

func (s *Service) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.cfg.Root, filepath.FromSlash(p))
}

// CompareCategories 对照规则声明与实际产出的二级目录（BR-3 §6）。
func (s *Service) CompareCategories(actual []string) (onlyDeclared, onlyActual []string) {
	return s.cfg.Rules.CompareCategories(actual)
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
		strmRel, err = strm.SeriesEpisodeRelPath(category, title, year, parsed.Season, parsed.Episode, parsed.Quality)
	default:
		strmRel, err = strm.MovieRelPath(category, title, year, parsed.Quality)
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
	return pickCandidate(cands, parsed)
}

func pickCandidate(cands []Candidate, parsed Parsed) (Candidate, float64) {
	best := cands[0]
	bestScore := -1.0
	for _, c := range cands {
		sc := scoreCandidate(c, parsed)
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

func scoreCandidate(c Candidate, p Parsed) float64 {
	score := 0.0
	a, b := normalizeTitle(c.Title), normalizeTitle(p.Title)
	switch {
	case a != "" && a == b:
		score += 1.0
	case a != "" && b != "" && (strings.Contains(a, b) || strings.Contains(b, a)):
		score += 0.7
	default:
		score += 0.2
	}
	if p.Year > 0 && c.Year > 0 {
		if p.Year == c.Year {
			score += 0.2
		} else {
			score -= 0.3
		}
	}
	if c.Score > 0 {
		score += c.Score
	}
	return score
}
