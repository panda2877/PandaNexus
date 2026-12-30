package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/ratelimit"
)

const (
	defaultTMDBBaseURL   = "https://api.themoviedb.org/3"
	defaultTMDBImageBase = "https://image.tmdb.org/t/p"
	defaultPosterSize    = "w500"
	defaultFanartSize    = "w1280"
	// 剧照与 logo 用 w500（TMDB 的 logo 合法尺寸：w92/w154/w185/w300/w500/original）；
	// 演员头像用 w185（TMDB profile 的标准尺寸）。
	defaultStillsSize    = "w500"
	defaultHeadshotSize  = "w185"
	defaultFailThreshold = 3
	defaultMaxImageBytes = 10 << 20
	// 附加图片的数量缺省上限（配置未给时的兜底）。
	defaultMaxStills    = 3
	defaultMaxHeadshots = 5
)

// TMDBConfig 是真实 TMDB 刮削器配置（BR-4 §1/§2）。
type TMDBConfig struct {
	APIKey       string // v3 api_key；以 "eyJ" 开头视为 v4 Read Token（走 Authorization: Bearer）
	Lang         string // 默认 zh-CN
	FallbackLang string // 默认 en-US
	BaseURL      string // 默认 https://api.themoviedb.org/3（测试可覆盖为 httptest 地址）
	ImageBaseURL string // 默认 https://image.tmdb.org/t/p
	Client       *http.Client
	Limiter      *ratelimit.Limiter // BR-4 §4：串行 + 间隔抖动 + 失败退避
	// FailThreshold 是「TMDB 连续失败多少次判定为出网不可达」的阈值（默认 3）。
	FailThreshold int
	MaxImageBytes int64
	PosterSize    string
	FanartSize    string
	// StillsSize / HeadshotSize 是剧照与演员头像的取图尺寸（缺省 w500 / w185）。
	StillsSize   string
	HeadshotSize string
	// Assets 是「可选落地项」开关（BR-4 §3）：logo / 剧照 / 演员头像，默认全部关闭。
	Assets     AssetsConfig
	TimeoutSec int
}

// TMDBScraper 是真实 TMDB 刮削器：按 tmdb_id 取条目详情与图片字节。
// 全部请求经 httpclient 构造的客户端出网（BR-4.3）。
type TMDBScraper struct {
	cfg    TMDBConfig
	bearer bool

	// assets 是附加图片（logo/剧照/演员头像）的短期缓存：
	// 同一 tmdb_id 的 zh/en 两次抓取（语言回退）与剧集分集连刮只取一次图。
	assets *assetsCache

	mu    sync.Mutex
	fails int // 连续失败计数（成功即清零）
}

// NewTMDBScraper 构造真实 TMDB 刮削器并补齐默认值。
func NewTMDBScraper(cfg TMDBConfig) *TMDBScraper {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if strings.TrimSpace(cfg.Lang) == "" {
		cfg.Lang = LangZhCN
	}
	if strings.TrimSpace(cfg.FallbackLang) == "" {
		cfg.FallbackLang = LangEnUS
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultTMDBBaseURL
	}
	cfg.ImageBaseURL = strings.TrimRight(strings.TrimSpace(cfg.ImageBaseURL), "/")
	if cfg.ImageBaseURL == "" {
		cfg.ImageBaseURL = defaultTMDBImageBase
	}
	if cfg.FailThreshold <= 0 {
		cfg.FailThreshold = defaultFailThreshold
	}
	if cfg.MaxImageBytes <= 0 {
		cfg.MaxImageBytes = defaultMaxImageBytes
	}
	if cfg.PosterSize == "" {
		cfg.PosterSize = defaultPosterSize
	}
	if cfg.FanartSize == "" {
		cfg.FanartSize = defaultFanartSize
	}
	if cfg.StillsSize == "" {
		cfg.StillsSize = defaultStillsSize
	}
	if cfg.HeadshotSize == "" {
		cfg.HeadshotSize = defaultHeadshotSize
	}
	if cfg.Assets.MaxStills <= 0 {
		cfg.Assets.MaxStills = defaultMaxStills
	}
	if cfg.Assets.MaxHeadshots <= 0 {
		cfg.Assets.MaxHeadshots = defaultMaxHeadshots
	}
	if cfg.Client == nil {
		timeout := 20 * time.Second
		if cfg.TimeoutSec > 0 {
			timeout = time.Duration(cfg.TimeoutSec) * time.Second
		}
		cfg.Client = &http.Client{Timeout: timeout}
	}
	// 附加图片开关：enabled 是总开关，子开关只选种类。
	// 子开关开了但总开关没开 → 提醒一次，避免「配了却没落地」的静默坑。
	if !cfg.Assets.Enabled && (cfg.Assets.Logo || cfg.Assets.Stills || cfg.Assets.PersonHeadshots) {
		log.Printf("metadata: assets 已开子项（logo/stills/person_headshots）但 assets.enabled 为 false，附加图片不会落地")
	}
	return &TMDBScraper{cfg: cfg, bearer: strings.HasPrefix(cfg.APIKey, "eyJ"), assets: newAssetsCache()}
}

// Langs 返回首选语言与回退语言。
func (s *TMDBScraper) Langs() (string, string) { return s.cfg.Lang, s.cfg.FallbackLang }

// Probe 探测出网可达性（BR-4 §5）：代理不可达 → ErrNetwork；鉴权失败 → 鉴权错误。
func (s *TMDBScraper) Probe(ctx context.Context) error {
	if s.cfg.APIKey == "" {
		return errors.New("tmdb: api_key 未配置")
	}
	return s.getJSON(ctx, "/configuration", nil, &map[string]any{})
}

// Fetch 按 tmdb_id 取条目元数据与图片（BR-4 §1/§2）。
// 404 → 返回空卡片（未命中，由服务落 metadata_missing）；鉴权失败 → 鉴权错误；
// 传输错误 / 5xx / 429 连续达阈值 → ErrNetwork（触发队列挂起）。
func (s *TMDBScraper) Fetch(ctx context.Context, q Query) (Card, error) {
	if s.cfg.APIKey == "" {
		return Card{}, errors.New("tmdb: api_key 未配置")
	}
	kind := q.Kind
	if kind != "series" && kind != "tv" {
		kind = "movie"
	}
	lang := q.Lang
	if strings.TrimSpace(lang) == "" {
		lang = s.cfg.Lang
	}
	endpoint := "/movie"
	apiKind := "movie" // apiKind 是 TMDB 接口的资源段（附加图片接口与详情接口同段）
	if kind == "series" {
		endpoint = "/tv"
		apiKind = "tv"
	}
	endpoint = fmt.Sprintf("%s/%d", endpoint, q.TMDBID)

	var detail tmdbDetail
	params := url.Values{}
	params.Set("language", lang)
	params.Set("include_image_language", "zh,en,null")
	if err := s.getJSON(ctx, endpoint, params, &detail); err != nil {
		if errors.Is(err, errTMDBNotFound) {
			return Card{}, nil // 未命中：空卡片 → 服务落 metadata_missing
		}
		return Card{}, err
	}

	card := detail.toCard(kind, q.TMDBID)
	card.Season = q.Season
	card.Episode = q.Episode

	// 剧集分集信息（可选）：失败不阻断整体刮削。
	if kind == "series" && q.Season > 0 && q.Episode > 0 {
		epEndpoint := fmt.Sprintf("/tv/%d/season/%d/episode/%d", q.TMDBID, q.Season, q.Episode)
		var ep tmdbEpisode
		epParams := url.Values{}
		epParams.Set("language", lang)
		if err := s.getJSON(ctx, epEndpoint, epParams, &ep); err == nil {
			card.EpisodeTitle = ep.Name
			card.EpisodeOverview = ep.Overview
		}
	}

	// 图片：失败只跳过该图，不让整条刮削失败（但绝不写空文件）。
	if detail.PosterPath != "" {
		card.Poster = s.fetchImage(ctx, detail.PosterPath, s.cfg.PosterSize)
	}
	if detail.BackdropPath != "" {
		card.Fanart = s.fetchImage(ctx, detail.BackdropPath, s.cfg.FanartSize)
	}

	// 可选落地项（BR-4 §3）：logo / 剧照 / 演员头像。
	// 失败只记日志：不写空文件，也绝不影响上面 nfo/poster/fanart 的落地。
	s.fillAssets(ctx, &card, apiKind, q.TMDBID, detail.BackdropPath)
	return card, nil
}

var errTMDBNotFound = errors.New("tmdb: 条目未命中")

type tmdbDetail struct {
	ID               int64  `json:"id"`
	Title            string `json:"title"`
	Name             string `json:"name"`
	OriginalTitle    string `json:"original_title"`
	OriginalName     string `json:"original_name"`
	ReleaseDate      string `json:"release_date"`
	FirstAirDate     string `json:"first_air_date"`
	OriginalLanguage string `json:"original_language"`
	Overview         string `json:"overview"`
	PosterPath       string `json:"poster_path"`
	BackdropPath     string `json:"backdrop_path"`
	Status           string `json:"status"`
	NumberOfSeasons  int    `json:"number_of_seasons"`
	NumberOfEpisodes int    `json:"number_of_episodes"`
	Genres           []struct {
		Name string `json:"name"`
	} `json:"genres"`
	ProductionCountries []struct {
		ISO3166 string `json:"iso_3166_1"`
		Name    string `json:"name"`
	} `json:"production_countries"`
	OriginCountry []string `json:"origin_country"`
}

type tmdbEpisode struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Overview  string `json:"overview"`
	AirDate   string `json:"air_date"`
	SeasonNo  int    `json:"season_number"`
	EpisodeNo int    `json:"episode_number"`
}

func (d *tmdbDetail) toCard(kind string, tmdbID int64) Card {
	c := Card{TMDBID: tmdbID, Kind: kind, Overview: d.Overview, Language: d.OriginalLanguage}
	if kind == "series" {
		c.Title = firstNonEmpty(d.Name, d.OriginalName)
		c.OriginalTitle = firstNonEmpty(d.OriginalName, d.Name)
		c.Year = yearFromDate(d.FirstAirDate)
		if c.Year == 0 {
			c.Year = yearFromDate(d.ReleaseDate)
		}
		if len(d.OriginCountry) > 0 {
			c.Country = d.OriginCountry[0]
		}
	} else {
		c.Title = firstNonEmpty(d.Title, d.OriginalTitle)
		c.OriginalTitle = firstNonEmpty(d.OriginalTitle, d.Title)
		c.Year = yearFromDate(d.ReleaseDate)
		if c.Year == 0 {
			c.Year = yearFromDate(d.FirstAirDate)
		}
		if len(d.ProductionCountries) > 0 {
			c.Country = d.ProductionCountries[0].ISO3166
			if c.Country == "" {
				c.Country = d.ProductionCountries[0].Name
			}
		}
	}
	for _, g := range d.Genres {
		if strings.TrimSpace(g.Name) != "" {
			c.Genres = append(c.Genres, g.Name)
		}
	}
	return c
}

// getJSON 请求 TMDB JSON 接口并解析。错误分类：
//   - 传输错误（代理不可达 / DNS / 超时）→ 计入连续失败，达阈值返回 ErrNetwork；
//   - 401/403 → 鉴权错误（不计入网络失败，避免坏 Key 把队列永久挂起）；
//   - 404 → errTMDBNotFound；
//   - 429/5xx → 计入连续失败。
func (s *TMDBScraper) getJSON(ctx context.Context, endpoint string, q url.Values, out any) error {
	if q == nil {
		q = url.Values{}
	}
	if !s.bearer {
		q.Set("api_key", s.cfg.APIKey)
	}
	u := s.cfg.BaseURL + endpoint
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("tmdb: 构造请求失败 %s: %s", endpoint, s.sanitize(err.Error()))
	}
	req.Header.Set("Accept", "application/json")
	if s.bearer {
		req.Header.Set("Authorization", "Bearer "+s.cfg.APIKey)
	}

	var body []byte
	var status int
	runErr := s.do(ctx, func() error {
		resp, err := s.cfg.Client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		status = resp.StatusCode
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return fmt.Errorf("tmdb: 读取响应 %s 失败: %w", endpoint, err)
		}
		body = b
		return nil
	})
	if runErr != nil {
		// 只有调用方 ctx 被取消/超时才算「不是网络问题」；
		// 客户端自身超时（Client.Timeout）同样是出网不可达。
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// 传输级失败（连接被拒 / DNS / 超时）证据强：立即判出网不可达，
		// 让上层先自愈（换代理节点）再重试，而不是先记成普通失败。
		return s.transportFailure(endpoint, runErr)
	}
	switch {
	case status == http.StatusOK:
		s.resetFails()
	case status == http.StatusNotFound:
		return errTMDBNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("tmdb: 鉴权失败 HTTP %d（检查 API Key）", status)
	case status == http.StatusTooManyRequests || status >= 500:
		// HTTP 级失败：上游抖动常见，连续达阈值才判出网不可达。
		return s.httpFailure(endpoint, status)
	default:
		return fmt.Errorf("tmdb: 请求 %s 失败: HTTP %d body=%q", endpoint, status, truncateText(s.sanitize(string(body)), 200))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tmdb: 响应解析 %s 失败: %w body=%q", endpoint, err, truncateText(string(body), 200))
	}
	return nil
}

// networkFailure 记录一次连续失败；达到阈值判定出网不可达（ErrNetwork）。
// 保留给需要「连续计数」的场景；传输级与 HTTP 级失败分别见 transportFailure / httpFailure。
func (s *TMDBScraper) networkFailure(endpoint string, cause error) error {
	fails := s.bumpFails()
	cause = errors.New(s.sanitize(cause.Error()))
	if fails >= s.cfg.FailThreshold {
		return fmt.Errorf("%w: %s 连续失败 %d 次（%v）", ErrNetwork, endpoint, fails, cause)
	}
	return fmt.Errorf("tmdb: 请求 %s 失败: %w", endpoint, cause)
}

// transportFailure：传输级失败（连接被拒 / DNS / 超时）——立即判出网不可达。
func (s *TMDBScraper) transportFailure(endpoint string, cause error) error {
	fails := s.bumpFails()
	cause = errors.New(s.sanitize(cause.Error()))
	return fmt.Errorf("%w: %s 传输失败（连续 %d 次）: %v", ErrNetwork, endpoint, fails, cause)
}

// httpFailure：HTTP 级失败（5xx / 429）——连续达阈值才判出网不可达。
func (s *TMDBScraper) httpFailure(endpoint string, status int) error {
	fails := s.bumpFails()
	if fails >= s.cfg.FailThreshold {
		return fmt.Errorf("%w: %s 连续失败 %d 次（HTTP %d）", ErrNetwork, endpoint, fails, status)
	}
	return fmt.Errorf("tmdb: 请求 %s 失败: HTTP %d", endpoint, status)
}

// bumpFails 连续失败计数 +1，返回当前值。
func (s *TMDBScraper) bumpFails() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails++
	return s.fails
}

// sanitize 抹掉错误文本里的凭据（TMDB Key 会出现在 URL 里，随错误进日志/库/接口，必须脱敏）。
func (s *TMDBScraper) sanitize(msg string) string {
	if s.cfg.APIKey == "" {
		return msg
	}
	return strings.ReplaceAll(msg, s.cfg.APIKey, "***")
}

// Failures 返回当前连续失败次数。
func (s *TMDBScraper) Failures() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fails
}

// fetchImage 下载图片字节（image.tmdb.org）。失败返回 nil——宁可不写图，也不写空文件。
func (s *TMDBScraper) fetchImage(ctx context.Context, path, size string) []byte {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	u := s.cfg.ImageBaseURL + "/" + size + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	var buf []byte
	runErr := s.do(ctx, func() error {
		resp, err := s.cfg.Client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxImageBytes))
		if err != nil {
			return err
		}
		if len(b) == 0 {
			return errors.New("空图片")
		}
		buf = b
		return nil
	})
	if runErr != nil {
		return nil
	}
	return buf
}

// fillAssets 取并挂载「可选落地项」的附加图片（logo / 剧照 / 演员头像）。
// 口径（BR-4 §3）：默认关闭；开启后任何一步失败都只记日志——
// 附加图片取不到不影响 nfo 与 poster/fanart 的落地（刮削仍算成功）。
func (s *TMDBScraper) fillAssets(ctx context.Context, card *Card, kind string, tmdbID int64, mainBackdrop string) {
	a := s.cfg.Assets
	if !a.Enabled {
		return
	}
	key := fmt.Sprintf("%s/%d", kind, tmdbID)
	if b, ok := s.assets.get(key); ok {
		b.apply(card)
		return
	}
	var b assetBundle
	if a.Logo || a.Stills {
		s.fetchItemImages(ctx, kind, tmdbID, mainBackdrop, &b)
	}
	if a.PersonHeadshots {
		s.fetchPersonImages(ctx, kind, tmdbID, &b)
	}
	if b.empty() {
		return // 一张都没取到：不入缓存，下次抓取可重试
	}
	s.assets.put(key, b)
	b.apply(card)
}

// fetchItemImages 取条目附加图片（logo + 剧照）：GET {base}/movie|tv/{id}/images。
// 剧照跳过主背景（详情接口的 backdrop_path 已落成 fanart.jpg），避免同一张图落两遍。
func (s *TMDBScraper) fetchItemImages(ctx context.Context, kind string, tmdbID int64, mainBackdrop string, b *assetBundle) {
	var imgs tmdbImages
	endpoint := fmt.Sprintf("/%s/%d/images", kind, tmdbID)
	params := url.Values{}
	params.Set("include_image_language", "zh,en,null")
	if err := s.getJSON(ctx, endpoint, params, &imgs); err != nil {
		log.Printf("metadata: 取附加图片清单失败 %s/%d: %v", kind, tmdbID, err)
		return
	}
	if s.cfg.Assets.Logo {
		if path := pickLogo(imgs.Logos); path != "" {
			if data := s.fetchImage(ctx, path, s.cfg.StillsSize); len(data) > 0 {
				b.logo = Asset{Name: LogoFileName(extOfPath(path)), Data: data}
			} else {
				log.Printf("metadata: logo 下载失败 %s/%d: %s", kind, tmdbID, path)
			}
		}
	}
	if !s.cfg.Assets.Stills {
		return
	}
	max := s.cfg.Assets.MaxStills
	n := 0
	for _, im := range imgs.Backdrops {
		if n >= max {
			break
		}
		if im.FilePath == "" {
			continue
		}
		if mainBackdrop != "" && im.FilePath == mainBackdrop {
			continue // 主背景已落 fanart.jpg
		}
		data := s.fetchImage(ctx, im.FilePath, s.cfg.StillsSize)
		if len(data) == 0 {
			log.Printf("metadata: 剧照下载失败 %s/%d: %s", kind, tmdbID, im.FilePath)
			continue
		}
		n++
		b.stills = append(b.stills, Asset{Name: StillFileName(n, extOfPath(im.FilePath)), Data: data})
	}
}

// fetchPersonImages 取演员头像：GET {base}/movie|tv/{id}/credits → cast[] →
// 逐个 GET {base}/person/{id}/images → profiles[]（取前 MaxHeadshots 位演员）。
func (s *TMDBScraper) fetchPersonImages(ctx context.Context, kind string, tmdbID int64, b *assetBundle) {
	var credits tmdbCredits
	endpoint := fmt.Sprintf("/%s/%d/credits", kind, tmdbID)
	params := url.Values{}
	params.Set("language", s.cfg.Lang)
	if err := s.getJSON(ctx, endpoint, params, &credits); err != nil {
		log.Printf("metadata: 取演职员表失败 %s/%d: %v", kind, tmdbID, err)
		return
	}
	max := s.cfg.Assets.MaxHeadshots
	for _, cast := range credits.Cast {
		if len(b.people) >= max {
			break
		}
		if cast.ID <= 0 || strings.TrimSpace(cast.Name) == "" {
			continue
		}
		var pimgs tmdbPersonImages
		if err := s.getJSON(ctx, fmt.Sprintf("/person/%d/images", cast.ID), url.Values{}, &pimgs); err != nil {
			log.Printf("metadata: 取演员头像清单失败 person=%d: %v", cast.ID, err)
			continue
		}
		path := ""
		for _, p := range pimgs.Profiles {
			if p.FilePath != "" {
				path = p.FilePath
				break
			}
		}
		if path == "" {
			continue // 该演员没有头像：换下一位
		}
		data := s.fetchImage(ctx, path, s.cfg.HeadshotSize)
		if len(data) == 0 {
			log.Printf("metadata: 演员头像下载失败 person=%d: %s", cast.ID, path)
			continue
		}
		b.people = append(b.people, Asset{
			Dir:  assetPersonDir,
			Name: personFileName(cast.Name, extOfPath(path)),
			Data: data,
		})
	}
}

// pickLogo 选一张 logo：优先 PNG（Emby 的 clearlogo 约定用 PNG），否则取第一张。
func pickLogo(logos []tmdbImage) string {
	for _, l := range logos {
		if l.FilePath == "" {
			continue
		}
		if extOfPath(l.FilePath) == ".png" {
			return l.FilePath
		}
	}
	for _, l := range logos {
		if l.FilePath != "" {
			return l.FilePath
		}
	}
	return ""
}

// extOfPath 取 TMDB file_path 的扩展名（小写，含点）。
func extOfPath(p string) string {
	i := strings.LastIndex(p, ".")
	if i < 0 || i == len(p)-1 {
		return ""
	}
	return strings.ToLower(p[i:])
}

// tmdbImages 是 GET /movie|tv/{id}/images 的响应（BR-4 §3 可选落地项的取图来源）。
type tmdbImages struct {
	Logos     []tmdbImage `json:"logos"`
	Backdrops []tmdbImage `json:"backdrops"`
	Posters   []tmdbImage `json:"posters"`
}

// tmdbImage 是单张图片的元信息。
type tmdbImage struct {
	FilePath    string  `json:"file_path"`
	ISO6391     string  `json:"iso_639_1"`
	VoteAverage float64 `json:"vote_average"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
}

// tmdbCredits 是 GET /movie|tv/{id}/credits 的响应（演员头像的来源）。
type tmdbCredits struct {
	Cast []tmdbCastMember `json:"cast"`
}

// tmdbCastMember 是演职员表里的一位演员。
type tmdbCastMember struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Character string `json:"character"`
	Order     int    `json:"order"`
}

// tmdbPersonImages 是 GET /person/{id}/images 的响应（演员头像清单）。
type tmdbPersonImages struct {
	Profiles []tmdbImage `json:"profiles"`
}

// do 经节流器执行一次外部请求（BR-4 §4：串行 + 间隔抖动 + 失败退避）。
// 注意：**不在这里清零连续失败计数**——HTTP 5xx 也是「传输成功」，在这里清零会让
// HTTP 级失败永远累计不到阈值。计数只在拿到真正的成功响应时清（见 resetFails）。
func (s *TMDBScraper) do(ctx context.Context, fn func() error) error {
	if s.cfg.Limiter != nil {
		return s.cfg.Limiter.Do(ctx, fn)
	}
	return fn()
}

// resetFails 清零连续失败计数（拿到成功响应时调用）。
func (s *TMDBScraper) resetFails() {
	s.mu.Lock()
	s.fails = 0
	s.mu.Unlock()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func yearFromDate(date string) int {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return 0
	}
	y, err := strconv.Atoi(date[:4])
	if err != nil {
		return 0
	}
	return y
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
