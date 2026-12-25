// Package organize 实现 BR-3 整理与分类：文件名解析、分类规则、目标路径与移动、
// 未识别分支。只做「解析与匹配 + 移动重命名」，不做刮削（BR-4 负责）。
//
// 方案依据：docs/tech/br-03-organize-classify.md
//   - §2 识别与解析：片名/年份/季号/集号/质量 → 判定 movie / tv
//   - §3 目标路径：电影 <片名> (<年份>)/<片名> (<年份>) - 1080p.mkv；剧集 .../Season 01/... - S01E01.mkv
//   - §5 未识别：进 未识别/ 目录 + unmatched_item 记录
//   - §7 幂等：重复执行目标已存在 → skipped 不覆盖
package organize

import (
	"errors"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	KindMovie  = "movie"
	KindSeries = "series"
)

// ErrUnrecognized 表示文件名无法解析出片名（走未识别分支）。
var ErrUnrecognized = errors.New("organize: 无法从文件名解析出片名")

// Parsed 是文件名解析结果。
type Parsed struct {
	Raw     string
	Title   string
	Year    int
	Season  int
	Episode int
	Quality string
	Kind    string
}

var (
	episodeRe       = regexp.MustCompile(`(?i)(?:s(\d{1,2})[ ._-]?e(\d{1,3}))|(?:\b(\d{1,2})x(\d{1,2})\b)`)
	yearRe          = regexp.MustCompile(`(?:19|20)\d{2}`)
	qualityRe       = regexp.MustCompile(`(?i)(2160p|4k|1080p|1080i|720p|480p)`)
	bracketRe       = regexp.MustCompile(`[\[【（(][^\]】）)]*[\]】）)]`)
	dotUnderscoreRe = regexp.MustCompile(`[._]+`)
	spaceRe         = regexp.MustCompile(`\s+`)
)

// 非媒体文件后缀：这些是附属文件/索引文件，不作为整理输入。
var nonMediaExt = map[string]bool{
	".strm": true, ".nfo": true, ".jpg": true, ".jpeg": true, ".png": true,
	".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".idx": true,
	".txt": true, ".nfo.bak": true, ".iso.txt": true,
}

// ParseName 从待整理条目名解析片名、年份、季号、集号、质量与类型。
func ParseName(name string) (Parsed, error) {
	p := Parsed{Raw: name}
	base := strings.ReplaceAll(name, "\\", "/")
	base = path.Base(base)
	ext := strings.ToLower(path.Ext(base))
	if nonMediaExt[ext] {
		return p, ErrUnrecognized
	}
	base = strings.TrimSuffix(base, path.Ext(base))

	// 季/集
	if m := episodeRe.FindStringSubmatch(base); m != nil {
		p.Kind = KindSeries
		if m[1] != "" {
			p.Season, _ = strconv.Atoi(m[1])
			p.Episode, _ = strconv.Atoi(m[2])
		} else {
			p.Season, _ = strconv.Atoi(m[3])
			p.Episode, _ = strconv.Atoi(m[4])
		}
	} else {
		p.Kind = KindMovie
	}

	// 质量段（取不到则不写该段）
	p.Quality = strings.ToLower(qualityRe.FindString(base))

	// 标题与年份：取 季集标记 / 年份 中最早出现的位置之前的部分
	cut := len(base)
	if i := episodeRe.FindStringIndex(base); i != nil && i[0] < cut {
		cut = i[0]
	}
	if m := yearRe.FindStringIndex(base); m != nil {
		if y, err := strconv.Atoi(base[m[0]:m[1]]); err == nil && y <= 2035 {
			p.Year = y
			if m[0] < cut {
				cut = m[0]
			}
		}
	}

	title := base[:cut]
	title = bracketRe.ReplaceAllString(title, " ")
	title = dotUnderscoreRe.ReplaceAllString(title, " ")
	title = strings.TrimSpace(title)
	// 去掉尾部残留标点/括号
	title = strings.TrimRight(title, " -—–_[]【】()（）|,，.。:")
	title = strings.TrimLeft(title, " -—–_[]【】|,，.。:")
	title = spaceRe.ReplaceAllString(title, " ")
	title = strings.TrimSpace(title)
	if title == "" {
		return p, ErrUnrecognized
	}
	p.Title = title
	return p, nil
}
