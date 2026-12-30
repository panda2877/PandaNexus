package metadata

import (
	"context"
	"errors"
	"strings"
)

// ErrNetwork 表示出网不可达（代理探测失败或 TMDB 连续请求失败）——触发队列挂起（BR-4 §5）。
var ErrNetwork = errors.New("metadata: 出网不可达")

// Query 是一次抓取请求的参数。
type Query struct {
	TMDBID  int64
	Kind    string // movie | series
	Season  int
	Episode int
	Lang    string
}

// Scraper 是元数据抓取接口：真实实现走 TMDB（经代理出网），本地测试用 FakeScraper。
type Scraper interface {
	Fetch(ctx context.Context, q Query) (Card, error)
}

// Prober 是出网可达性探测接口：真实实现探 TMDB（BR-4 §5「恢复后自动续跑」的探测依据）。
// 未实现时服务退化为「靠下一次刮削结果判断是否恢复」。
type Prober interface {
	Probe(ctx context.Context) error
}

// FakeScraper 是本地假 TMDB：用内存卡片替代真实 API。
// Cards 为 zh-CN 源；ENCards 为 en-US 回退源（缺省时回退到 Cards）。
// Err 非 nil 时 Fetch 返回该错误（用 ErrNetwork 模拟出网不可达）。
type FakeScraper struct {
	Cards   map[int64]Card
	ENCards map[int64]Card
	Err     error
	Calls   []string // "lang" 记录，用于验证语言回退与调用次数
}

func (f *FakeScraper) Fetch(_ context.Context, q Query) (Card, error) {
	f.Calls = append(f.Calls, q.Lang)
	if f.Err != nil {
		return Card{}, f.Err
	}
	if q.Lang == LangEnUS && f.ENCards != nil {
		if c, ok := f.ENCards[q.TMDBID]; ok {
			return c, nil
		}
	}
	c, ok := f.Cards[q.TMDBID]
	if !ok {
		return Card{}, nil // 未命中：返回空卡片（Title 为空）
	}
	return c, nil
}

// fetchCard 按 BR-4 §2 做语言回退：zh-CN 优先，关键字段缺失时回退 en-US 补缺。
// 返回实际使用的语言与被补全的卡片。
func fetchCard(ctx context.Context, sc Scraper, q Query) (Card, string, error) {
	lang := q.Lang
	if strings.TrimSpace(lang) == "" {
		lang = LangZhCN
	}
	zh, err := sc.Fetch(ctx, Query{TMDBID: q.TMDBID, Kind: q.Kind, Season: q.Season, Episode: q.Episode, Lang: lang})
	if err != nil {
		return Card{}, lang, err
	}
	if !needsFallback(zh) {
		return zh, lang, nil
	}
	en, err2 := sc.Fetch(ctx, Query{TMDBID: q.TMDBID, Kind: q.Kind, Season: q.Season, Episode: q.Episode, Lang: LangEnUS})
	if err2 != nil {
		// en 拉取失败不影响已拿到的 zh 结果（zh 有标题时）；zh 为空才把错误上抛
		if strings.TrimSpace(zh.Title) == "" {
			return Card{}, lang, err2
		}
		return zh, lang, nil
	}
	if en.Title != "" || en.Overview != "" {
		zh = mergeCard(zh, en)
		lang = lang + "+" + LangEnUS
	}
	return zh, lang, nil
}

func needsFallback(c Card) bool {
	return strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Overview) == "" || len(c.Genres) == 0
}

// mergeCard 用回退语言补全缺失字段；已有字段与图片（优先中文）不被覆盖。
//
// 附加图片（BR-4.7 的 logo / 剧照 / 演员头像）同样参与补全：zh 分支取图失败、
// en 分支取到时，不能因为「回退只补标量字段」就把这批图丢掉。
func mergeCard(primary, fallback Card) Card {
	out := primary
	if strings.TrimSpace(out.Title) == "" {
		out.Title = fallback.Title
	}
	if strings.TrimSpace(out.OriginalTitle) == "" {
		out.OriginalTitle = fallback.OriginalTitle
	}
	if out.Year == 0 {
		out.Year = fallback.Year
	}
	if strings.TrimSpace(out.Overview) == "" {
		out.Overview = fallback.Overview
	}
	if len(out.Genres) == 0 {
		out.Genres = fallback.Genres
	}
	if out.Language == "" {
		out.Language = fallback.Language
	}
	if out.Country == "" {
		out.Country = fallback.Country
	}
	if len(out.Poster) == 0 {
		out.Poster = fallback.Poster
	}
	if len(out.Fanart) == 0 {
		out.Fanart = fallback.Fanart
	}
	// 可选落地项（BR-4.7）：各自独立补全，任何一种取到就落地。
	if !out.Logo.valid() {
		out.Logo = fallback.Logo
	}
	if len(out.Stills) == 0 {
		out.Stills = fallback.Stills
	}
	if len(out.PersonImages) == 0 {
		out.PersonImages = fallback.PersonImages
	}
	if out.TMDBID == 0 {
		out.TMDBID = fallback.TMDBID
	}
	if out.EpisodeTitle == "" {
		out.EpisodeTitle = fallback.EpisodeTitle
	}
	if out.EpisodeOverview == "" {
		out.EpisodeOverview = fallback.EpisodeOverview
	}
	return out
}
