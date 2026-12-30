// Package metadata 实现 BR-4 元数据刮削的本地桩：
// NFO 渲染、元数据/图片本地原子落地、语言回退、字段级锁定、出网不可达挂起队列。
//
// 方案依据：docs/tech/br-04-metadata-scraping.md
//   - §2 语言：zh-CN 优先，缺字段回退 en-US；海报优先中文
//   - §3 落地：本地 Emby 媒体库目录（与 .strm 同目录结构），默认落地清单见 FilesFor
//   - §5 出网不可达：立即挂起整个队列 + 告警一次，恢复后自动续跑；绝不写空元数据
//   - §6 缺失标记：metadata_missing
//   - §7 人工修正字段级锁定
package metadata

import (
	"encoding/xml"
	"strconv"
	"strings"
)

const (
	LangZhCN = "zh-CN"
	LangEnUS = "en-US"
)

// Card 是一个条目的元数据（TMDB 数据结构的最小集 + 图片字节）。
type Card struct {
	TMDBID        int64
	Kind          string // movie | series
	Title         string
	OriginalTitle string
	Year          int
	Overview      string
	Genres        []string
	Language      string
	Country       string
	Poster        []byte
	Fanart        []byte
	// 可选落地项（BR-4 §3「可选（默认关）」那一行）：logo / 剧照 / 演员头像。
	// 抓取阶段（tmdb.go）挂载，落地阶段（writer.go）写盘；默认关闭时始终为空。
	Logo         Asset   // clearlogo（Name 为空 = 没有）
	Stills       []Asset // 剧照：fanart_2.jpg、fanart_3.jpg…（不覆盖主背景 fanart.jpg）
	PersonImages []Asset // 演员头像：person/<演员名>.jpg
	// 剧集分集信息（Kind=series 时用）
	Season          int
	Episode         int
	EpisodeTitle    string
	EpisodeOverview string
}

// 可人工锁定的字段名（BR-4 §7 字段级锁定）。
const (
	FieldTitle         = "title"
	FieldOriginalTitle = "original_title"
	FieldOverview      = "overview"
	FieldYear          = "year"
	FieldGenres        = "genres"
)

// FieldNames 返回可人工锁定的字段名清单（界面下拉与接口校验共用）。
func FieldNames() []string {
	return []string{FieldTitle, FieldOriginalTitle, FieldOverview, FieldYear, FieldGenres}
}

// ValidField 判断字段名是否在可锁定清单内。
func ValidField(name string) bool {
	for _, f := range FieldNames() {
		if f == name {
			return true
		}
	}
	return false
}

// ApplyLocks 把已锁定字段的人工值覆盖到卡片上（锁定后不被自动覆盖）。
// genres 值以 "/" 或 "," 分隔；year 需为整数，非法值忽略。
func ApplyLocks(c Card, locked map[string]string) Card {
	if len(locked) == 0 {
		return c
	}
	if v, ok := locked[FieldTitle]; ok && v != "" {
		c.Title = v
	}
	if v, ok := locked[FieldOriginalTitle]; ok && v != "" {
		c.OriginalTitle = v
	}
	if v, ok := locked[FieldOverview]; ok && v != "" {
		c.Overview = v
	}
	if v, ok := locked[FieldYear]; ok && v != "" {
		if y, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			c.Year = y
		}
	}
	if v, ok := locked[FieldGenres]; ok && v != "" {
		parts := strings.FieldsFunc(v, func(r rune) bool { return r == '/' || r == ',' || r == '，' })
		var gs []string
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				gs = append(gs, s)
			}
		}
		if len(gs) > 0 {
			c.Genres = gs
		}
	}
	return c
}

const xmlHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n"

type movieXML struct {
	XMLName       xml.Name `xml:"movie"`
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle,omitempty"`
	Year          int      `xml:"year,omitempty"`
	Plot          string   `xml:"plot,omitempty"`
	TMDBID        int64    `xml:"tmdbid,omitempty"`
	Language      string   `xml:"language,omitempty"`
	Country       string   `xml:"country,omitempty"`
	Genres        []string `xml:"genre,omitempty"`
}

type tvshowXML struct {
	XMLName       xml.Name `xml:"tvshow"`
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle,omitempty"`
	Year          int      `xml:"year,omitempty"`
	Plot          string   `xml:"plot,omitempty"`
	TMDBID        int64    `xml:"tmdbid,omitempty"`
	Language      string   `xml:"language,omitempty"`
	Country       string   `xml:"country,omitempty"`
	Genres        []string `xml:"genre,omitempty"`
}

type episodeXML struct {
	XMLName      xml.Name `xml:"episodedetails"`
	Title        string   `xml:"title"`
	Season       int      `xml:"season,omitempty"`
	Episode      int      `xml:"episode,omitempty"`
	Plot         string   `xml:"plot,omitempty"`
	TMDBID       int64    `xml:"tmdbid,omitempty"`
	ShowTitle    string   `xml:"showtitle,omitempty"`
	AiredYear    int      `xml:"year,omitempty"`
	OriginalShow string   `xml:"originalshowtitle,omitempty"`
}

// MovieNFO 渲染电影 NFO（最小集）。
func MovieNFO(c Card) []byte {
	b, _ := xml.MarshalIndent(movieXML{
		Title: c.Title, OriginalTitle: c.OriginalTitle, Year: c.Year, Plot: c.Overview,
		TMDBID: c.TMDBID, Language: c.Language, Country: c.Country, Genres: c.Genres,
	}, "", "  ")
	return append([]byte(xmlHeader), b...)
}

// TVShowNFO 渲染剧集 NFO（最小集）。
func TVShowNFO(c Card) []byte {
	b, _ := xml.MarshalIndent(tvshowXML{
		Title: c.Title, OriginalTitle: c.OriginalTitle, Year: c.Year, Plot: c.Overview,
		TMDBID: c.TMDBID, Language: c.Language, Country: c.Country, Genres: c.Genres,
	}, "", "  ")
	return append([]byte(xmlHeader), b...)
}

// EpisodeNFO 渲染分集 NFO（最小集）。
func EpisodeNFO(c Card) []byte {
	title := c.EpisodeTitle
	if title == "" {
		title = c.Title
	}
	plot := c.EpisodeOverview
	if plot == "" {
		plot = c.Overview
	}
	b, _ := xml.MarshalIndent(episodeXML{
		Title: title, Season: c.Season, Episode: c.Episode, Plot: plot,
		TMDBID: c.TMDBID, ShowTitle: c.Title, AiredYear: c.Year, OriginalShow: c.OriginalTitle,
	}, "", "  ")
	return append([]byte(xmlHeader), b...)
}
