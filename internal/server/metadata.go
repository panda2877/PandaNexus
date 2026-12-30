// metadata.go BR-4 元数据刮削：Service 接线（TMDB 客户端 + 代理出网 + 节流）、整理完成事件触发、路由注册。
package server

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"pandanexus/internal/httpclient"
	"pandanexus/internal/metadata"
	"pandanexus/internal/organize"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/store"
)

// prepareMetadata 构造 BR-4 刮削服务。
// 未配置 TMDB API Key 时不启动（刮削无法进行），但接口与页面仍可用（展示缺失与人工修正）。
func (s *Server) prepareMetadata() {
	if s.metadata != nil {
		return
	}
	if !s.cfg.Metadata.Enabled {
		return
	}
	apiKey := strings.TrimSpace(s.cfg.TMDB.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	}
	if apiKey == "" {
		log.Printf("metadata: 未配置 TMDB API Key（tmdb.api_key），刮削服务未启动")
		return
	}
	// BR-4.3：刮削请求必须经代理出网；代理地址非法直接不启动（不静默直连）。
	client, err := httpclient.New(s.cfg.Proxy.URL, 20*time.Second)
	if err != nil {
		log.Printf("metadata: 代理配置非法（proxy.url），刮削服务未启动: %v", err)
		return
	}
	// BR-4 §4：串行 + 最小间隔 + 抖动 + 失败退避（复用 BR-R1 的节流器）。
	limiter := ratelimit.New(ratelimit.Config{
		MinGap:      time.Duration(s.cfg.Metadata.MinGapMS) * time.Millisecond,
		Jitter:      s.cfg.Metadata.Jitter,
		BackoffBase: time.Duration(s.cfg.Metadata.BackoffBaseMS) * time.Millisecond,
		BackoffMax:  time.Duration(s.cfg.Metadata.BackoffMaxMS) * time.Millisecond,
	})
	// BR-4 §3 可选落地项（logo / 剧照 / 演员头像）：默认全关；子开关开着但总开关关着要告警（防「配了却没落地」）。
	ab := s.cfg.Metadata.Assets
	if !ab.Enabled && (ab.Logo || ab.Stills || ab.PersonHeadshots) {
		log.Printf("metadata: 可选落地项子开关已开但 metadata.assets.enabled=false，不落地附加图片")
	}
	scraper := metadata.NewTMDBScraper(metadata.TMDBConfig{
		APIKey:        apiKey,
		Lang:          s.cfg.TMDB.Lang,
		FallbackLang:  s.cfg.TMDB.FallbackLang,
		BaseURL:       s.cfg.TMDB.BaseURL,
		ImageBaseURL:  s.cfg.TMDB.ImageBaseURL,
		Client:        client,
		Limiter:       limiter,
		FailThreshold: s.cfg.Metadata.FailThreshold,
		MaxImageBytes: int64(s.cfg.Metadata.MaxImageMB) << 20,
		Assets: metadata.AssetsConfig{
			Enabled:         ab.Enabled,
			Logo:            ab.Logo,
			Stills:          ab.Stills,
			PersonHeadshots: ab.PersonHeadshots,
			MaxStills:       ab.MaxStills,
			MaxHeadshots:    ab.MaxHeadshots,
		},
	})
	svc := metadata.NewService(s.st, scraper, metadata.Config{Root: s.cfg.Media.Root})
	svc.SetProber(scraper)
	// 刮削落盘后触发 Emby 库刷新（BR-4.2；INV-1 已关实时监视器，Emby 不会自己发现新 nfo/图片）。
	// 钩子只建一次：刮削落盘与自动入库共用同一实例——同一次刮削既有元数据落盘又有 .strm 写入，
	// Emby 扫一次就够，各刷一次没有意义（库扫描有成本）。
	var refreshHook func(ctx context.Context) error
	if s.cfg.Emby.LibraryRefresh {
		refreshHook = s.embyRefreshHook()
		svc.SetRefreshEmby(refreshHook)
	}
	// W-13 入库自动化：刮削落定 → 自动入库 → Emby 扫库。
	// 刮削 worker 是串行的，钩子里不做并发入库（避免与下一个条目的刮削抢 115）。
	if s.cfg.Library.AutoIndex {
		svc.SetOnScraped(s.onScrapedIndexed(refreshHook))
	}
	// 出网不可达时先自愈（换代理节点）再重试，而不是直接挂起队列（BR-4 §5）。
	if s.proxyMgr != nil {
		svc.SetRecover(s.proxyRecoverHook)
	}
	s.metadata = svc
	log.Printf("metadata: 刮削服务已就绪（代理 %s，间隔 %dms±%.0f%%，连续失败阈值 %d，恢复探测 %ds，刮削落定自动入库 %v）",
		proxyState(s.cfg.Proxy.URL), s.cfg.Metadata.MinGapMS, s.cfg.Metadata.Jitter*100,
		s.cfg.Metadata.FailThreshold, s.cfg.Metadata.ResumeIntervalSec, s.cfg.Library.AutoIndex)
}

// proxyState 返回可安全打印的代理状态（不打印地址本身，避免凭据进日志）。
func proxyState(url string) string {
	if strings.TrimSpace(url) == "" {
		return "未配置（直连）"
	}
	return "已配置"
}

// Metadata 返回刮削服务（未配置 API Key 时为 nil）。
func (s *Server) Metadata() *metadata.Service { return s.metadata }

// registerMetadataRoutes 注册 BR-4 的 REST API 与 SSR 页面（全部需会话）。
func (s *Server) registerMetadataRoutes() {
	// REST API
	s.mux.HandleFunc("GET /api/v1/metadata/overview", s.withAuth(s.handleAPIMetadataOverview))
	s.mux.HandleFunc("GET /api/v1/metadata/items", s.withAuth(s.handleAPIMetadataItems))
	s.mux.HandleFunc("GET /api/v1/metadata/tasks", s.withAuth(s.handleAPIMetadataTasks))
	s.mux.HandleFunc("GET /api/v1/metadata/missing", s.withAuth(s.handleAPIMetadataMissing))
	s.mux.HandleFunc("GET /api/v1/metadata/locks", s.withAuth(s.handleAPIMetadataLocksGet))
	s.mux.HandleFunc("PUT /api/v1/metadata/locks", s.withAuth(s.handleAPIMetadataLocksPut))
	s.mux.HandleFunc("DELETE /api/v1/metadata/locks", s.withAuth(s.handleAPIMetadataLocksDelete))
	s.mux.HandleFunc("POST /api/v1/metadata/scrape", s.withAuth(s.handleAPIMetadataScrape))
	s.mux.HandleFunc("POST /api/v1/metadata/scrape-all", s.withAuth(s.handleAPIMetadataScrapeAll))

	// SSR 页面
	s.mux.HandleFunc("GET /metadata", s.withAuth(s.handleMetadataPage))
	s.mux.HandleFunc("POST /metadata/scrape", s.withAuth(s.handleMetadataScrapePage))
	s.mux.HandleFunc("POST /metadata/scrape-all", s.withAuth(s.handleMetadataScrapeAllPage))
	s.mux.HandleFunc("POST /metadata/lock", s.withAuth(s.handleMetadataLockPage))
	s.mux.HandleFunc("POST /metadata/unlock", s.withAuth(s.handleMetadataUnlockPage))
}

// onOrganized 是 BR-3 整理完成事件 → BR-4 自动刮削（BR-4 §4 触发条件）。
func (s *Server) onOrganized(ctx context.Context, res organize.Result) {
	if s.metadata == nil || !s.cfg.Metadata.ScrapeOnOrganize {
		return
	}
	if res.Match == nil || res.Match.TMDBID <= 0 {
		return
	}
	dir, epDir := metadata.TargetDirs(res.StrmRelPath)
	if dir == "" {
		return
	}
	s.metadata.Enqueue(metadata.Request{
		MediaItemID: res.MediaItemID,
		TMDBID:      res.Match.TMDBID,
		Kind:        res.Match.Kind,
		DirRel:      dir,
		EpisodeDir:  epDir,
		Season:      res.Parsed.Season,
		Episode:     res.Parsed.Episode,
	})
}

// onScrapedIndexed 是「刮削落定 → 自动入库」的钩子（W-13 入库自动化）。
// 入库 = 写 .strm + 落 strm_link + 推进「已刮削 → 已入库」（library.Index 幂等，重复触发不重写）。
// refreshHook 与刮削落盘共用同一实例：一次刮削既有元数据落盘又有 .strm 写入，Emby 扫一次就够。
// 没有 pickcode 的条目跳过：Index 会退化成取 115 直链（UA 绑定、会过期、还要续期），
// 批量场景下是灾难——这类条目先跑 --action backfill-pickcode 补录 pickcode。
func (s *Server) onScrapedIndexed(refreshHook func(ctx context.Context) error) func(ctx context.Context, mediaItemID int64) error {
	return func(ctx context.Context, mediaItemID int64) error {
		var strmRel string
		if s.library == nil {
			log.Printf("library: 未绑定 115 凭据，刮削落定不自动入库 item=%d", mediaItemID)
			return nil
		}
		if s.st != nil {
			mi, err := s.st.GetMediaItem(ctx, mediaItemID)
			if err != nil {
				return err
			}
			if strings.TrimSpace(mi.P115Pickcode) == "" {
				log.Printf("library: 条目没有 pickcode，跳过自动入库 item=%d（先跑 --action backfill-pickcode 补录）", mediaItemID)
				return nil
			}
			strmRel = mi.StrmRelPath
		}
		res, err := s.library.Index(ctx, mediaItemID, 0)
		if err != nil {
			return err
		}
		log.Printf("library: 刮削落定自动入库 item=%d state=%s written=%v url_changed=%v",
			mediaItemID, res.State, res.Written, res.URLChanged)
		if refreshHook != nil {
			if rerr := refreshHook(ctx); rerr != nil {
				log.Printf("library: 自动入库后触发 Emby 库刷新失败（不影响已写入的 .strm）: %v", rerr)
			}
		}
		if strmRel == "" && s.st != nil {
			if mi, merr := s.st.GetMediaItem(ctx, mediaItemID); merr == nil {
				strmRel = mi.StrmRelPath
			}
		}
		// BR-5.8 方案 A：扫库后异步预热 Emby 探测（失败只记日志）。
		s.embyPrewarmItem(mediaItemID, strmRel)
		return nil
	}
}

// metadataRequestFor 由媒体条目构造刮削请求（目录取自 .strm 相对路径，保证与 .strm 同目录）。
func (s *Server) metadataRequestFor(ctx context.Context, itemID int64) (metadata.Request, error) {
	if s.st == nil {
		return metadata.Request{}, errors.New("store 未配置")
	}
	mi, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return metadata.Request{}, err
	}
	if mi.TMDBID <= 0 {
		return metadata.Request{}, errors.New("条目没有 tmdb_id（未识别）")
	}
	dir, epDir := metadata.TargetDirs(mi.StrmRelPath)
	if dir == "" {
		return metadata.Request{}, errors.New("条目缺少 strm_rel_path（尚未整理入库）")
	}
	season, episode := metadata.ParseSE(mi.StrmRelPath)
	return metadata.Request{
		MediaItemID: mi.ID,
		TMDBID:      mi.TMDBID,
		Kind:        mi.Kind,
		DirRel:      dir,
		EpisodeDir:  epDir,
		Season:      season,
		Episode:     episode,
	}, nil
}

// metadataItems 汇总条目 + 最近刮削任务 + 锁定字段（列表页与 API 共用）。
func (s *Server) metadataItems(ctx context.Context, limit int) ([]metadataItemView, error) {
	items, err := s.st.ListMediaItemsForScrape(ctx, limit)
	if err != nil {
		return nil, err
	}
	tasks, err := s.st.ListMetadataTasks(ctx, limit*4)
	if err != nil {
		return nil, err
	}
	latest := map[int64]store.MetadataTask{}
	for _, t := range tasks {
		if _, ok := latest[t.MediaItemID]; !ok {
			latest[t.MediaItemID] = t
		}
	}
	locks, err := s.st.LockedFieldsByItem(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]metadataItemView, 0, len(items))
	for _, mi := range items {
		v := metadataItemView{
			ID: mi.ID, Title: mi.Title, Year: mi.Year, Kind: mi.Kind, TMDBID: mi.TMDBID,
			State: mi.State, StrmRelPath: mi.StrmRelPath, Locks: locks[mi.ID],
		}
		if t, ok := latest[mi.ID]; ok {
			v.TaskState = t.State
			v.TaskReason = t.Reason
			v.TaskLang = t.Lang
			v.TaskElapsed = t.ElapsedMS
		}
		out = append(out, v)
	}
	return out, nil
}
