package organize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TMDBSearcherConfig 是 TMDB 检索配置（BR-4 / BR-3 真实 Searcher 实现）。
type TMDBSearcherConfig struct {
	APIKey       string       // v3 api_key；若以 "eyJ" 开头视为 v4 Bearer token（走 Authorization: Bearer）
	Lang         string       // 默认 "zh-CN"
	FallbackLang string       // 默认 "en-US"
	BaseURL      string       // 默认 "https://api.themoviedb.org/3"（测试可覆盖为 httptest）
	Client       *http.Client // 空则默认 20s 超时
	MaxDetail    int          // 每次 Search 最多补充详情的候选数，默认 5
}

// TMDBSearcher 用 TMDB v3 API（或 v4 Bearer token）实现 organize.Searcher。
type TMDBSearcher struct {
	apiKey       string
	bearer       bool
	lang         string
	fallbackLang string
	baseURL      string
	client       *http.Client
	maxDetail    int
}

const (
	defaultTMDBBaseURL = "https://api.themoviedb.org/3"
	defaultTMDBLang    = "zh-CN"
	defaultTMDBFBLang  = "en-US"
)

var (
	errTMDBNoAPIKey = errors.New("tmdb: api_key 未配置")
	imdbIDRe        = regexp.MustCompile(`(?i)^tt\d+$`)
)

// NewTMDBSearcher 构造 TMDB 检索器并填充默认值。
func NewTMDBSearcher(cfg TMDBSearcherConfig) *TMDBSearcher {
	apiKey := strings.TrimSpace(cfg.APIKey)
	s := &TMDBSearcher{
		apiKey:       apiKey,
		bearer:       strings.HasPrefix(apiKey, "eyJ"),
		lang:         strings.TrimSpace(cfg.Lang),
		fallbackLang: strings.TrimSpace(cfg.FallbackLang),
		baseURL:      strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		client:       cfg.Client,
		maxDetail:    cfg.MaxDetail,
	}
	if s.lang == "" {
		s.lang = defaultTMDBLang
	}
	if s.fallbackLang == "" {
		s.fallbackLang = defaultTMDBFBLang
	}
	if s.baseURL == "" {
		s.baseURL = defaultTMDBBaseURL
	}
	if s.client == nil {
		s.client = &http.Client{Timeout: 20 * time.Second}
	}
	if s.maxDetail <= 0 {
		s.maxDetail = 5
	}
	return s
}

// Search 实现 organize.Searcher：按 query/year/kind 检索候选。
// kind=="series" 查 /search/tv；kind=="movie" 查 /search/movie；
// kind=="" 两个都查并合并（movie 在前）。
// query 形如 tt1234567 时走 IMDb /find 检索。
func (s *TMDBSearcher) Search(ctx context.Context, query string, year int, kind string) ([]Candidate, error) {
	if s.apiKey == "" {
		return nil, errTMDBNoAPIKey
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("tmdb: 查询词为空")
	}
	if imdbIDRe.MatchString(query) {
		return s.SearchByIMDB(ctx, query)
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "":
		movies, err := s.searchMovie(ctx, query, year)
		if err != nil {
			return nil, err
		}
		tvs, err := s.searchTV(ctx, query, year)
		if err != nil {
			return nil, err
		}
		out := append(movies, tvs...)
		s.enrich(ctx, out)
		return out, nil
	case KindMovie:
		out, err := s.searchMovie(ctx, query, year)
		if err != nil {
			return nil, err
		}
		s.enrich(ctx, out)
		return out, nil
	case KindSeries:
		out, err := s.searchTV(ctx, query, year)
		if err != nil {
			return nil, err
		}
		s.enrich(ctx, out)
		return out, nil
	default:
		return nil, fmt.Errorf("tmdb: 不支持的 kind %q", kind)
	}
}

// SearchByIMDB 通过 IMDb ID 走 /find/{imdb_id}?external_source=imdb_id 检索。
func (s *TMDBSearcher) SearchByIMDB(ctx context.Context, imdbID string) ([]Candidate, error) {
	if s.apiKey == "" {
		return nil, errTMDBNoAPIKey
	}
	imdbID = strings.ToLower(strings.TrimSpace(imdbID))
	if !imdbIDRe.MatchString(imdbID) {
		return nil, fmt.Errorf("tmdb: 非法 IMDb ID %q", imdbID)
	}
	q := url.Values{
		"external_source": {"imdb_id"},
		"language":        {s.lang},
	}
	var env struct {
		MovieResults []tmdbMovieResult `json:"movie_results"`
		TVResults    []tmdbTVResult    `json:"tv_results"`
	}
	if err := s.getJSON(ctx, "/find/"+url.PathEscape(imdbID), q, &env); err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(env.MovieResults)+len(env.TVResults))
	for _, m := range env.MovieResults {
		out = append(out, movieResultToCandidate(m))
	}
	for _, t := range env.TVResults {
		out = append(out, tvResultToCandidate(t))
	}
	s.enrich(ctx, out)
	return out, nil
}

type tmdbMovieResult struct {
	ID               int64  `json:"id"`
	Title            string `json:"title"`
	OriginalTitle    string `json:"original_title"`
	ReleaseDate      string `json:"release_date"`
	OriginalLanguage string `json:"original_language"`
	Overview         string `json:"overview"`
}

type tmdbTVResult struct {
	ID               int64    `json:"id"`
	Name             string   `json:"name"`
	OriginalName     string   `json:"original_name"`
	FirstAirDate     string   `json:"first_air_date"`
	OriginalLanguage string   `json:"original_language"`
	OriginCountry    []string `json:"origin_country"`
	Overview         string   `json:"overview"`
}

func movieResultToCandidate(m tmdbMovieResult) Candidate {
	return Candidate{
		TMDBID:        m.ID,
		Kind:          KindMovie,
		Title:         m.Title,
		OriginalTitle: m.OriginalTitle,
		Year:          yearFromDate(m.ReleaseDate),
		Language:      m.OriginalLanguage,
		Overview:      m.Overview,
	}
}

func tvResultToCandidate(t tmdbTVResult) Candidate {
	c := Candidate{
		TMDBID:        t.ID,
		Kind:          KindSeries,
		Title:         t.Name,
		OriginalTitle: t.OriginalName,
		Year:          yearFromDate(t.FirstAirDate),
		Language:      t.OriginalLanguage,
		Overview:      t.Overview,
	}
	if len(t.OriginCountry) > 0 {
		c.Country = t.OriginCountry[0]
	}
	return c
}

func (s *TMDBSearcher) searchMovie(ctx context.Context, query string, year int) ([]Candidate, error) {
	q := url.Values{
		"query":    {query},
		"language": {s.lang},
	}
	if year > 0 {
		q.Set("year", strconv.Itoa(year))
	}
	var env struct {
		Results []tmdbMovieResult `json:"results"`
	}
	if err := s.getJSON(ctx, "/search/movie", q, &env); err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(env.Results))
	for _, r := range env.Results {
		out = append(out, movieResultToCandidate(r))
	}
	return out, nil
}

func (s *TMDBSearcher) searchTV(ctx context.Context, query string, year int) ([]Candidate, error) {
	q := url.Values{
		"query":    {query},
		"language": {s.lang},
	}
	if year > 0 {
		q.Set("first_air_date_year", strconv.Itoa(year))
	}
	var env struct {
		Results []tmdbTVResult `json:"results"`
	}
	if err := s.getJSON(ctx, "/search/tv", q, &env); err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(env.Results))
	for _, r := range env.Results {
		out = append(out, tvResultToCandidate(r))
	}
	return out, nil
}

type tmdbDetail struct {
	ID                  int64    `json:"id"`
	Title               string   `json:"title"`
	Name                string   `json:"name"`
	OriginalTitle       string   `json:"original_title"`
	OriginalName        string   `json:"original_name"`
	ReleaseDate         string   `json:"release_date"`
	FirstAirDate        string   `json:"first_air_date"`
	OriginalLanguage    string   `json:"original_language"`
	OriginCountry       []string `json:"origin_country"`
	ProductionCountries []struct {
		ISO3166 string `json:"iso_3166_1"`
		Name    string `json:"name"`
	} `json:"production_countries"`
	Genres []struct {
		Name string `json:"name"`
	} `json:"genres"`
	Overview string `json:"overview"`
}

func (d *tmdbDetail) title(kind string) string {
	if kind == KindSeries {
		return d.Name
	}
	return d.Title
}

func (d *tmdbDetail) displayTitle(kind string) string {
	if kind == KindSeries {
		if d.Name != "" {
			return d.Name
		}
		return d.OriginalName
	}
	if d.Title != "" {
		return d.Title
	}
	return d.OriginalTitle
}

func (d *tmdbDetail) originalTitle(kind string) string {
	if kind == KindSeries {
		if d.OriginalName != "" {
			return d.OriginalName
		}
		return d.Name
	}
	if d.OriginalTitle != "" {
		return d.OriginalTitle
	}
	return d.Title
}

func (d *tmdbDetail) date(kind string) string {
	if kind == KindSeries {
		if d.FirstAirDate != "" {
			return d.FirstAirDate
		}
		return d.ReleaseDate
	}
	if d.ReleaseDate != "" {
		return d.ReleaseDate
	}
	return d.FirstAirDate
}

// enrich 对前 MaxDetail 个候选补充详情；单个详情失败不影响整体。
func (s *TMDBSearcher) enrich(ctx context.Context, cands []Candidate) {
	n := s.maxDetail
	if n > len(cands) {
		n = len(cands)
	}
	for i := 0; i < n; i++ {
		c := &cands[i]
		endpoint := "/movie"
		if c.Kind == KindSeries {
			endpoint = "/tv"
		}
		endpoint = fmt.Sprintf("%s/%d", endpoint, c.TMDBID)
		var d tmdbDetail
		if err := s.fetchDetail(ctx, endpoint, s.lang, &d); err != nil {
			continue // 详情失败保留搜索结果字段
		}
		if d.title(c.Kind) == "" && s.fallbackLang != "" && s.fallbackLang != s.lang {
			var fb tmdbDetail
			if err := s.fetchDetail(ctx, endpoint, s.fallbackLang, &fb); err == nil {
				mergeDetailFallback(&d, &fb, c.Kind)
			}
		}
		applyDetail(c, &d)
	}
}

func (s *TMDBSearcher) fetchDetail(ctx context.Context, endpoint, lang string, out *tmdbDetail) error {
	q := url.Values{}
	if lang != "" {
		q.Set("language", lang)
	}
	return s.getJSON(ctx, endpoint, q, out)
}

func mergeDetailFallback(d, fb *tmdbDetail, kind string) {
	if d.title(kind) == "" {
		d.Title = fb.Title
		d.Name = fb.Name
	}
	if d.OriginalTitle == "" {
		d.OriginalTitle = fb.OriginalTitle
	}
	if d.OriginalName == "" {
		d.OriginalName = fb.OriginalName
	}
	if d.ReleaseDate == "" {
		d.ReleaseDate = fb.ReleaseDate
	}
	if d.FirstAirDate == "" {
		d.FirstAirDate = fb.FirstAirDate
	}
	if d.Overview == "" {
		d.Overview = fb.Overview
	}
	if len(d.Genres) == 0 {
		d.Genres = fb.Genres
	}
	if len(d.OriginCountry) == 0 {
		d.OriginCountry = fb.OriginCountry
	}
	if len(d.ProductionCountries) == 0 {
		d.ProductionCountries = fb.ProductionCountries
	}
	if d.OriginalLanguage == "" {
		d.OriginalLanguage = fb.OriginalLanguage
	}
}

func applyDetail(c *Candidate, d *tmdbDetail) {
	if t := d.displayTitle(c.Kind); t != "" {
		c.Title = t
	}
	if ot := d.originalTitle(c.Kind); ot != "" {
		c.OriginalTitle = ot
	}
	if y := yearFromDate(d.date(c.Kind)); y > 0 {
		c.Year = y
	}
	if d.OriginalLanguage != "" {
		c.Language = d.OriginalLanguage
	}
	if c.Kind == KindSeries {
		if len(d.OriginCountry) > 0 && d.OriginCountry[0] != "" {
			c.Country = d.OriginCountry[0]
		}
	} else {
		if len(d.OriginCountry) > 0 && d.OriginCountry[0] != "" {
			c.Country = d.OriginCountry[0]
		} else if len(d.ProductionCountries) > 0 && d.ProductionCountries[0].ISO3166 != "" {
			c.Country = d.ProductionCountries[0].ISO3166
		}
	}
	if len(d.Genres) > 0 {
		genres := make([]string, 0, len(d.Genres))
		for _, g := range d.Genres {
			if g.Name != "" {
				genres = append(genres, g.Name)
			}
		}
		if len(genres) > 0 {
			c.Genres = genres
		}
	}
	if d.Overview != "" {
		c.Overview = d.Overview
	}
}

func (s *TMDBSearcher) getJSON(ctx context.Context, endpoint string, q url.Values, out any) error {
	if q == nil {
		q = url.Values{}
	}
	if !s.bearer {
		q.Set("api_key", s.apiKey)
	}
	u := s.baseURL + endpoint
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("tmdb: 构造请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if s.bearer {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("tmdb: 请求 %s 失败: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("tmdb: 读取响应 %s 失败: %w", endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tmdb: 请求 %s 失败: HTTP %d body=%q", endpoint, resp.StatusCode, truncateText(string(body), 200))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tmdb: 响应解析 %s 失败: %w body=%q", endpoint, err, truncateText(string(body), 200))
	}
	return nil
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

// Detail 实现 organize.Detailer：按 TMDB ID 取详情（父栏目绑定补全语种/类型/年份）。
func (s *TMDBSearcher) Detail(ctx context.Context, tmdbID int64, kind string) (Candidate, error) {
	if s.apiKey == "" {
		return Candidate{}, errTMDBNoAPIKey
	}
	if tmdbID <= 0 {
		return Candidate{}, fmt.Errorf("tmdb: 非法 TMDB ID %d", tmdbID)
	}
	if kind == "" {
		kind = KindSeries
	}
	endpoint := fmt.Sprintf("/movie/%d", tmdbID)
	if kind == KindSeries {
		endpoint = fmt.Sprintf("/tv/%d", tmdbID)
	}
	var d tmdbDetail
	if err := s.fetchDetail(ctx, endpoint, s.lang, &d); err != nil {
		return Candidate{}, err
	}
	if d.title(kind) == "" && s.fallbackLang != "" && s.fallbackLang != s.lang {
		var fb tmdbDetail
		if err := s.fetchDetail(ctx, endpoint, s.fallbackLang, &fb); err == nil {
			mergeDetailFallback(&d, &fb, kind)
		}
	}
	c := Candidate{TMDBID: tmdbID, Kind: kind}
	applyDetail(&c, &d)
	return c, nil
}

// ListEpisodes 实现 organize.EpisodeLister：按季取 TMDB 分集列表（集号/集名/air_date）。
func (s *TMDBSearcher) ListEpisodes(ctx context.Context, tmdbID int64, season int) ([]Episode, error) {
	if s.apiKey == "" {
		return nil, errTMDBNoAPIKey
	}
	if tmdbID <= 0 || season < 1 {
		return nil, fmt.Errorf("tmdb: 非法剧集/季参数 tmdbID=%d season=%d", tmdbID, season)
	}
	type tmdbEpisode struct {
		EpisodeNumber int    `json:"episode_number"`
		Name          string `json:"name"`
		AirDate       string `json:"air_date"`
	}
	type seasonResp struct {
		Episodes []tmdbEpisode `json:"episodes"`
	}
	fetch := func(lang string) ([]Episode, error) {
		q := url.Values{}
		if lang != "" {
			q.Set("language", lang)
		}
		var resp seasonResp
		endpoint := fmt.Sprintf("/tv/%d/season/%d", tmdbID, season)
		if err := s.getJSON(ctx, endpoint, q, &resp); err != nil {
			return nil, err
		}
		out := make([]Episode, 0, len(resp.Episodes))
		for _, e := range resp.Episodes {
			if e.EpisodeNumber <= 0 {
				continue
			}
			out = append(out, Episode{Number: e.EpisodeNumber, Name: e.Name, AirDate: e.AirDate})
		}
		return out, nil
	}
	eps, err := fetch(s.lang)
	if err != nil {
		return nil, err
	}
	if s.fallbackLang != "" && s.fallbackLang != s.lang {
		needFallback := false
		for _, e := range eps {
			if e.Name == "" {
				needFallback = true
				break
			}
		}
		if needFallback {
			if fb, err := fetch(s.fallbackLang); err == nil {
				byNum := make(map[int]Episode, len(fb))
				for _, e := range fb {
					byNum[e.Number] = e
				}
				for i := range eps {
					if eps[i].Name == "" {
						if f, ok := byNum[eps[i].Number]; ok {
							eps[i].Name = f.Name
						}
					}
					if eps[i].AirDate == "" {
						if f, ok := byNum[eps[i].Number]; ok {
							eps[i].AirDate = f.AirDate
						}
					}
				}
			}
		}
	}
	return eps, nil
}
