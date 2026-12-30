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
	"fmt"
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
	Raw        string
	Title      string
	Year       int
	Season     int
	Episode    int
	Quality    string
	Kind       string
	AirDate    string   // (YYYYMMDD) → YYYY-MM-DD，用于 TMDB 集 air_date 匹配
	Segment    string   // 文件名中的段子名（如 人间正道（四）再遇有缘人）
	ParentDirs []string // 源路径父目录（用于父栏目绑定与段子名候选）
}

var (
	episodeRe       = regexp.MustCompile(`(?i)(?:s(\d{1,2})[ ._-]?e(\d{1,4}))|(?:\b(\d{1,2})x(\d{1,2})\b)`)
	yearRe          = regexp.MustCompile(`(?:19|20)\d{2}`)
	qualityRe       = regexp.MustCompile(`(?i)(2160p|4k|1080p|1080i|720p|480p)`)
	bracketRe       = regexp.MustCompile(`[\[【（(][^\]】）)]*[\]】）)]`)
	cnOrdinalRe     = regexp.MustCompile(`（[一二三四五六七八九十百零〇两\d]+）`)
	cnSeasonRe      = regexp.MustCompile(`第([一二三四五六七八九十百零〇两\d]+)季`)
	dateTokenRe     = regexp.MustCompile(`[（(]((?:19|20)\d{2})(\d{2})(\d{2})[）)]`)
	seasonDirRe     = regexp.MustCompile(`(?i)^(?:s(\d{1,2})|season[ ._-]?(\d{1,2}))$`)
	dotUnderscoreRe = regexp.MustCompile(`[._]+`)
	spaceRe         = regexp.MustCompile(`\s+`)
)

// 非媒体文件后缀：这些是附属文件/索引文件，不作为整理输入。
var nonMediaExt = map[string]bool{
	".strm": true, ".nfo": true, ".jpg": true, ".jpeg": true, ".png": true,
	".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".idx": true,
	".txt": true, ".nfo.bak": true, ".iso.txt": true,
}

// ParseName 从待整理条目名（可含父目录）解析片名、年份、季号、集号、质量与类型。
func ParseName(name string) (Parsed, error) {
	p := Parsed{Raw: name}
	rawSlash := strings.ReplaceAll(name, "\\", "/")
	if dir := path.Dir(rawSlash); dir != "." && dir != "/" {
		for _, d := range strings.Split(strings.Trim(dir, "/"), "/") {
			if strings.TrimSpace(d) != "" {
				p.ParentDirs = append(p.ParentDirs, d)
			}
		}
	}
	base := path.Base(rawSlash)
	ext := strings.ToLower(path.Ext(base))
	if nonMediaExt[ext] {
		return p, ErrUnrecognized
	}
	stem := strings.TrimSuffix(base, path.Ext(base))

	// 质量段（取不到则不写该段）
	p.Quality = strings.ToLower(qualityRe.FindString(stem))

	// 父目录中的季号（S02 / Season 2 / 第2季）
	parentSeason := 0
	for _, d := range p.ParentDirs {
		if s := seasonFromDir(d); s > 0 {
			parentSeason = s
		}
	}

	// 季/集标记 SxxEyy / NxN
	epIdx := -1
	if loc := episodeRe.FindStringSubmatchIndex(stem); loc != nil {
		p.Kind = KindSeries
		epIdx = loc[0]
		if loc[2] >= 0 {
			p.Season, _ = strconv.Atoi(stem[loc[2]:loc[3]])
			p.Episode, _ = strconv.Atoi(stem[loc[4]:loc[5]])
		} else {
			p.Season, _ = strconv.Atoi(stem[loc[6]:loc[7]])
			p.Episode, _ = strconv.Atoi(stem[loc[8]:loc[9]])
		}
	}

	// 中文季后缀 第N季（如 坑王驾到第4季）
	seasonStart, seasonEnd := -1, -1
	if loc := cnSeasonRe.FindStringSubmatchIndex(stem); loc != nil {
		p.Kind = KindSeries
		seasonStart, seasonEnd = loc[0], loc[1]
		if p.Season == 0 {
			p.Season = cnNumber(stem[loc[2]:loc[3]])
		}
	}
	if p.Season == 0 && parentSeason > 0 {
		p.Season = parentSeason
	}
	if p.Season > 0 {
		p.Kind = KindSeries
	}

	// 播出日期 (YYYYMMDD)：不作为 Year，作为 air_date 候选
	dateStart, dateEnd := -1, -1
	if loc := dateTokenRe.FindStringSubmatchIndex(stem); loc != nil {
		dateStart, dateEnd = loc[0], loc[1]
		p.AirDate = fmt.Sprintf("%s-%s-%s", stem[loc[2]:loc[3]], stem[loc[4]:loc[5]], stem[loc[6]:loc[7]])
	}

	// 年份：排除 (YYYYMMDD) 内部与相邻数字（避免 20191005 被截出 2019）
	yearVal, yearStart := findYear(stem, dateStart, dateEnd)
	if yearVal > 0 {
		p.Year = yearVal
	}

	// 标题：取最早标记之前的片段（季集 / 第N季 / 播出日期 / 年份）
	cut := len(stem)
	if epIdx >= 0 && epIdx < cut {
		cut = epIdx
	}
	if seasonStart >= 0 && seasonStart < cut {
		cut = seasonStart
	}
	if dateStart >= 0 && dateStart < cut {
		cut = dateStart
	}
	if yearStart >= 0 && yearStart < cut {
		cut = yearStart
	}
	title := cleanText(stem[:cut])
	if title == "" || isNonTitle(title) {
		// 父目录纳入标题：文件名只有序号/日期/季号时用最近的父目录名兜底
		for i := len(p.ParentDirs) - 1; i >= 0; i-- {
			d := p.ParentDirs[i]
			if seasonFromDir(d) > 0 || isInboxLikeDir(d) {
				continue
			}
			if t := cleanText(d); t != "" && !isNonTitle(t) {
				title = t
				break
			}
		}
	}
	if title == "" {
		return p, ErrUnrecognized
	}
	p.Title = title

	// 段子名：第N季/播出日期之后的剩余部分（如 人间正道（四）再遇有缘人）
	var segRaw string
	switch {
	case dateStart >= 0:
		segRaw = stem[dateEnd:]
	case seasonStart >= 0:
		segRaw = stem[seasonEnd:]
	}
	if segRaw != "" {
		seg := cleanSegment(segRaw)
		if seg != "" && seg != p.Title && !isNonTitle(seg) {
			p.Segment = seg
		}
	}

	if p.Kind == "" {
		p.Kind = KindMovie
	}
	return p, nil
}

func seasonFromDir(d string) int {
	if m := seasonDirRe.FindStringSubmatch(strings.TrimSpace(d)); m != nil {
		if m[1] != "" {
			n, _ := strconv.Atoi(m[1])
			return n
		}
		n, _ := strconv.Atoi(m[2])
		return n
	}
	if m := cnSeasonRe.FindStringSubmatch(d); m != nil {
		return cnNumber(m[1])
	}
	return 0
}

func isInboxLikeDir(d string) bool {
	switch strings.TrimSpace(d) {
	case "待整理", "未识别":
		return true
	}
	return false
}

// findYear 返回不在 [dateStart,dateEnd) 内、且不与其他数字相连的合法年份。
func findYear(s string, dateStart, dateEnd int) (int, int) {
	for _, loc := range yearRe.FindAllStringIndex(s, -1) {
		if dateStart >= 0 && loc[0] >= dateStart && loc[1] <= dateEnd {
			continue
		}
		if loc[0] > 0 && s[loc[0]-1] >= '0' && s[loc[0]-1] <= '9' {
			continue
		}
		if loc[1] < len(s) && s[loc[1]] >= '0' && s[loc[1]] <= '9' {
			continue
		}
		y, err := strconv.Atoi(s[loc[0]:loc[1]])
		if err == nil && y >= 1900 && y <= 2035 {
			return y, loc[0]
		}
	}
	return 0, -1
}

func isNonTitle(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	// 纯数字/日期/质量/季集
	allDigits := true
	for _, r := range s {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	if qualityRe.FindString(s) == s || dateTokenRe.FindString(s) == s || episodeRe.FindString(s) == s || cnSeasonRe.FindString(s) == s {
		return true
	}
	return false
}

// cleanText 清洗标题片段：保留中文括号序号（如 （七）），去掉其它括号、分隔符与尾部标点。
func cleanText(s string) string {
	var held []string
	s = cnOrdinalRe.ReplaceAllStringFunc(s, func(m string) string {
		held = append(held, m)
		return fmt.Sprintf("\x01%d\x01", len(held)-1)
	})
	s = bracketRe.ReplaceAllString(s, " ")
	s = dotUnderscoreRe.ReplaceAllString(s, " ")
	for i, h := range held {
		s = strings.ReplaceAll(s, fmt.Sprintf("\x01%d\x01", i), h)
	}
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, " -—–_[]()【】|,，.。:（")
	s = strings.TrimLeft(s, " -—–_[]()【】|,，.。:）")
	s = spaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func cleanSegment(s string) string {
	s = episodeRe.ReplaceAllString(s, " ")
	s = qualityRe.ReplaceAllString(s, " ")
	s = yearRe.ReplaceAllString(s, " ")
	return cleanText(s)
}

func cnNumber(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	units := map[rune]int{'十': 10, '百': 100}
	total, current := 0, 0
	for _, r := range s {
		if d, ok := digits[r]; ok {
			current = d
		} else if u, ok := units[r]; ok {
			if current == 0 {
				current = 1
			}
			total += current * u
			current = 0
		} else {
			return 0
		}
	}
	return total + current
}
