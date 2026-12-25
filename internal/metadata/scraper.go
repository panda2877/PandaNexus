package metadata

import (
	"context"
	"errors"
	"strings"
)

// ErrNetwork 表示出网不可达（代理探测失败或 TMDB 连续请求失败）——触发队列挂起（BR-4 §5）。
var ErrNetwork = errors.New("metadata: 出网不可达")

// Scraper 是元数据抓取接口：真实实现走 TMDB（经代理出网），本地测试用 FakeScraper。
type Scraper interface {
	Fetch(ctx context.Context, tmdbID int64, lang string) (Card, error)
}

// FakeScraper 是本地假 TMDB（P3 桩）：用内存卡片替代真实 API。
// Cards 为 zh-CN 源；ENCards 为 en-US 回退源（缺省时回退到 Cards）。
// Err 非 nil 时Fetch 返回该错误（用 ErrNetwork 模拟出网不可达）。
type FakeScraper struct {
	Cards   map[int64]Card
	ENCards map[int64]Card
	Err     error
	Calls   []string // "id:lang" 记录，用于验证语言回退与调用次数
}

func (f *FakeScraper) Fetch(_ context.Context, tmdbID int64, lang string) (Card, error) {
	f.Calls = append(f.Calls, lang)
	if f.Err != nil {
		return Card{}, f.Err
	}
	if lang == LangEnUS && f.ENCards != nil {
		if c, ok := f.ENCards[tmdbID]; ok {
			return c, nil
		}
	}
	c, ok := f.Cards[tmdbID]
	if !ok {
		return Card{}, nil // 未命中：返回空卡片（Title 为空）
	}
	return c, nil
}

// fetchCard 按 BR-4 §2 做语言回退：zh-CN 优先，关键字段缺失时回退 en-US 补缺。
// 返回实际使用的语言与被补全的卡片。
func fetchCard(ctx context.Context, sc Scraper, tmdbID int64) (Card, string, error) {
	zh, err := sc.Fetch(ctx, tmdbID, LangZhCN)
	if err != nil {
		return Card{}, LangZhCN, err
	}
	lang := LangZhCN
	if needsFallback(zh) {
		en, err2 := sc.Fetch(ctx, tmdbID, LangEnUS)
		if err2 != nil {
			// en 拉取失败不影响已拿到的 zh 结果（zh 有标题时）；zh 为空才把错误上抛
			if strings.TrimSpace(zh.Title) == "" {
				return Card{}, LangZhCN, err2
			}
			return zh, lang, nil
		}
		if en.Title != "" || en.Overview != "" {
			zh = mergeCard(zh, en)
			lang = LangZhCN + "+" + LangEnUS
		}
	}
	return zh, lang, nil
}

func needsFallback(c Card) bool {
	return strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Overview) == "" || len(c.Genres) == 0
}

// mergeCard 用回退语言补全缺失字段；已有字段与图片（优先中文）不被覆盖。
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
	if out.TMDBID == 0 {
		out.TMDBID = fallback.TMDBID
	}
	return out
}
