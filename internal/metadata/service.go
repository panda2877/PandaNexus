package metadata

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
}

// Request 是一次刮削请求。
type Request struct {
	MediaItemID int64
	TMDBID      int64
	Kind        string // movie | series
	DirRel      string // 相对媒体库根的目录（与 .strm 同目录结构）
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

// Service 是刮削服务（BR-4）：串行队列 + 挂起/恢复 + 缺失标记 + 字段级锁定。
type Service struct {
	st      *store.Store
	scraper Scraper
	cfg     Config

	suspended bool
	alerted   bool
	queue     []Request
}

// NewService 构造刮削服务。
func NewService(st *store.Store, scraper Scraper, cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{st: st, scraper: scraper, cfg: cfg}
}

// Suspended 报告刮削队列是否处于挂起状态。
func (s *Service) Suspended() bool { return s.suspended }

// Queue 返回当前挂起队列的副本。
func (s *Service) Queue() []Request {
	out := make([]Request, len(s.queue))
	copy(out, s.queue)
	return out
}

func (s *Service) enqueue(req Request) {
	k := req.key()
	for _, q := range s.queue {
		if q.key() == k {
			return
		}
	}
	s.queue = append(s.queue, req)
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
	if s.suspended {
		s.enqueue(req)
		res := Result{TaskID: taskID, State: StateSuspendedNetwork, Reason: "已挂起：等待出网恢复", Lang: LangZhCN}
		res.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
		return res, s.st.UpdateMetadataTask(ctx, store.MetadataTask{
			ID: taskID, Lang: LangZhCN, State: StateSuspendedNetwork, Reason: res.Reason, ElapsedMS: res.ElapsedMS,
		})
	}
	return s.run(ctx, req, taskID, start)
}

func (s *Service) run(ctx context.Context, req Request, taskID int64, start time.Time) (Result, error) {
	res := Result{TaskID: taskID}
	finish := func(state, reason, lang string) (Result, error) {
		res.State = state
		res.Reason = reason
		res.Lang = lang
		res.ElapsedMS = s.cfg.Now().Sub(start).Milliseconds()
		return res, s.st.UpdateMetadataTask(ctx, store.MetadataTask{
			ID: taskID, Lang: lang, State: state, Reason: reason, ElapsedMS: res.ElapsedMS,
		})
	}

	card, lang, err := fetchCard(ctx, s.scraper, req.TMDBID)
	if err != nil {
		elapsed := s.cfg.Now().Sub(start).Milliseconds()
		if errors.Is(err, ErrNetwork) {
			// 出网不可达：挂起整个队列 + 只告警一次；不写任何文件（BR-4 §5）
			s.suspended = true
			s.enqueue(req)
			if !s.alerted {
				s.alerted = true
				res.Alerted = true
			}
			_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, "tmdb", LangZhCN, false, elapsed)
			return finish(StateSuspendedNetwork, "出网不可达: "+err.Error(), LangZhCN)
		}
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "fetch_error: "+err.Error())
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, "tmdb", LangZhCN, false, elapsed)
		s.advanceScraped(ctx, req.MediaItemID)
		return finish(StateFailed, err.Error(), LangZhCN)
	}

	// 未命中：不出文件，记 metadata_missing，仍算「已刮削」（BR-4 §9）
	if strings.TrimSpace(card.Title) == "" {
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "tmdb_not_found")
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, "tmdb", lang, false, s.cfg.Now().Sub(start).Milliseconds())
		s.advanceScraped(ctx, req.MediaItemID)
		return finish(StateMissing, "tmdb 未命中", lang)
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

	wres, werr := WriteDir(s.cfg.Root, req.DirRel, card, locked)
	if werr != nil {
		_ = s.st.InsertMetadataMissing(ctx, req.MediaItemID, "write_error: "+werr.Error())
		_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, "tmdb", lang, false, s.cfg.Now().Sub(start).Milliseconds())
		s.advanceScraped(ctx, req.MediaItemID)
		return finish(StateFailed, werr.Error(), lang)
	}
	res.Written = wres.Written
	res.Skipped = wres.Skipped
	_ = s.st.InsertScrapeStat(ctx, req.MediaItemID, "tmdb", lang, true, s.cfg.Now().Sub(start).Milliseconds())
	s.advanceScraped(ctx, req.MediaItemID)
	return finish(StateDone, "", lang)
}

// Resume 在出网恢复后自动续跑挂起队列（BR-4 §5）。
// 返回本次成功处理的条目数；仍不可达则保持挂起。
func (s *Service) Resume(ctx context.Context) (int, error) {
	if !s.suspended {
		return 0, nil
	}
	pending := s.queue
	s.queue = nil
	processed := 0
	for i, req := range pending {
		start := s.cfg.Now()
		taskID, err := s.st.InsertMetadataTask(ctx, store.MetadataTask{
			MediaItemID: req.MediaItemID, TMDBID: req.TMDBID, Kind: req.Kind, State: "pending",
		})
		if err != nil {
			s.queue = append([]Request{req}, pending[i+1:]...)
			s.suspended = true
			return processed, err
		}
		s.suspended = false // 允许 run 重新判断
		res, err := s.run(ctx, req, taskID, start)
		if err != nil {
			s.queue = append([]Request{req}, pending[i+1:]...)
			s.suspended = true
			return processed, err
		}
		if res.State == StateSuspendedNetwork {
			// run 已把 req 重新入队；补上剩余
			s.queue = append(s.queue, pending[i+1:]...)
			s.suspended = true
			return processed, nil
		}
		processed++
	}
	// 队列清空 → 完全恢复（下次故障重新告警）
	s.suspended = false
	s.alerted = false
	return processed, nil
}

func (s *Service) advanceScraped(ctx context.Context, mediaItemID int64) {
	if mediaItemID > 0 {
		_ = s.st.UpdateMediaItemState(ctx, mediaItemID, "已刮削", "")
	}
}
