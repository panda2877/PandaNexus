package organize

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// crossKindBlocked 实现「Kind 双查时的短名闸门」：短标题/泛词且无年份/季/集信息时，
// 不允许跨 kind 匹配（例如电影名 封神/全家福 撞到同名电视剧/电影的另一 kind）。
func crossKindBlocked(c Candidate, p Parsed) bool {
	if p.Kind == "" || c.Kind == "" || p.Kind == c.Kind {
		return false
	}
	if p.Year != 0 || p.Season != 0 || p.Episode != 0 || p.AirDate != "" {
		return false
	}
	return shortOrGenericTitle(p.Title)
}

var genericTitleWords = map[string]bool{
	"封神": true, "全家福": true, "人间正道": true, "因果报": true,
	"济公传": true, "刘罗锅": true, "天残岭": true, "水浒之宋江": true,
	"全集": true, "合集": true, "电影": true, "电视剧": true, "综艺": true,
	"动画": true, "纪录片": true, "未分类": true,
}

func shortOrGenericTitle(s string) bool {
	s = strings.TrimSpace(s)
	if genericTitleWords[s] {
		return true
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return len([]rune(b.String())) <= 5
}

func cleanSlashPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = path.Clean(p)
	if p == "." {
		return ""
	}
	return strings.Trim(p, "/")
}

// relToInbox 返回源路径相对 inbox_dir 的 slash 路径（用于父栏目绑定匹配）。
func (s *Service) relToInbox(srcPath string) string {
	p := strings.ReplaceAll(strings.TrimSpace(srcPath), "\\", "/")
	root := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(s.cfg.Root), "\\", "/"), "/")
	if root != "" && strings.HasPrefix(p, root+"/") {
		p = strings.TrimPrefix(p, root+"/")
	}
	p = strings.Trim(p, "/")
	inbox := strings.Trim(strings.ReplaceAll(strings.TrimSpace(s.cfg.InboxDir), "\\", "/"), "/")
	if inbox != "" {
		if p == inbox {
			return ""
		}
		if strings.HasPrefix(p, inbox+"/") {
			p = strings.TrimPrefix(p, inbox+"/")
		}
	}
	return p
}

// matchSeriesBinding 找到最具体的父栏目绑定（路径前缀匹配；最长路径优先）。
func (s *Service) matchSeriesBinding(srcPath string) (SeriesBinding, bool) {
	if len(s.cfg.SeriesBindings) == 0 {
		return SeriesBinding{}, false
	}
	rel := s.relToInbox(srcPath)
	if rel == "" {
		return SeriesBinding{}, false
	}
	inbox := strings.Trim(strings.ReplaceAll(strings.TrimSpace(s.cfg.InboxDir), "\\", "/"), "/")
	bindings := append([]SeriesBinding(nil), s.cfg.SeriesBindings...)
	sort.SliceStable(bindings, func(i, j int) bool {
		return len(bindings[i].Path) > len(bindings[j].Path)
	})
	for _, b := range bindings {
		bp := cleanSlashPath(b.Path)
		if inbox != "" && strings.HasPrefix(bp, inbox+"/") {
			bp = strings.TrimPrefix(bp, inbox+"/")
		}
		if bp == "" || b.TMDBID <= 0 {
			continue
		}
		if rel == bp || strings.HasPrefix(rel, bp+"/") {
			return b, true
		}
	}
	return SeriesBinding{}, false
}

// candidateForBinding 用绑定信息构造候选，并尽量从 TMDB 详情/搜索补全语种/类型/年份。
func (s *Service) candidateForBinding(ctx context.Context, b SeriesBinding) Candidate {
	c := Candidate{
		TMDBID:   b.TMDBID,
		Kind:     KindSeries,
		Title:    strings.TrimSpace(b.Title),
		Year:     b.Year,
		Language: strings.TrimSpace(b.Language),
		Country:  strings.TrimSpace(b.Country),
		Genres:   append([]string(nil), b.Genres...),
	}
	if s.searcher == nil {
		if c.Title == "" {
			c.Title = fmt.Sprintf("TMDB-%d", b.TMDBID)
		}
		return c
	}
	if d, ok := s.searcher.(Detailer); ok {
		if dc, err := d.Detail(ctx, b.TMDBID, KindSeries); err == nil {
			mergeBindingCandidate(&c, dc)
			return c
		}
	}
	if c.Language == "" || len(c.Genres) == 0 || c.Title == "" || c.Year == 0 {
		q := c.Title
		if q == "" {
			q = strings.TrimSpace(b.Title)
		}
		if q != "" {
			if cands, err := s.searcher.Search(ctx, q, b.Year, KindSeries); err == nil {
				for _, cand := range cands {
					if cand.TMDBID == b.TMDBID {
						mergeBindingCandidate(&c, cand)
						break
					}
				}
			}
		}
	}
	if c.Title == "" {
		c.Title = fmt.Sprintf("TMDB-%d", b.TMDBID)
	}
	return c
}

func mergeBindingCandidate(dst *Candidate, src Candidate) {
	if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.Year == 0 {
		dst.Year = src.Year
	}
	if dst.Language == "" {
		dst.Language = src.Language
	}
	if dst.Country == "" {
		dst.Country = src.Country
	}
	if len(dst.Genres) == 0 {
		dst.Genres = append([]string(nil), src.Genres...)
	}
	if dst.OriginalTitle == "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if dst.Overview == "" {
		dst.Overview = src.Overview
	}
}

// resolveEpisode 按 TMDB 分集列表定位集号：air_date 优先，其次集名（去空格/全半角归一）。
func (s *Service) resolveEpisode(ctx context.Context, best Candidate, parsed Parsed, srcPath string) (int, string, error) {
	lister, ok := s.searcher.(EpisodeLister)
	if !ok {
		return 0, "matching: 无法定位集号（searcher 不支持集列表）", nil
	}
	eps, err := lister.ListEpisodes(ctx, best.TMDBID, parsed.Season)
	if err != nil {
		return 0, "", err
	}
	if len(eps) == 0 {
		return 0, fmt.Sprintf("matching: TMDB 无 S%02d 集列表", parsed.Season), nil
	}
	if ep := matchEpisodeByAirDate(eps, parsed.AirDate); ep > 0 {
		return ep, "", nil
	}
	if ep := matchEpisodeByName(eps, episodeNameCandidates(parsed, srcPath, best.Title)); ep > 0 {
		return ep, "", nil
	}
	return 0, "matching: 无法定位集号", nil
}

func matchEpisodeByAirDate(eps []Episode, airDate string) int {
	want := digitsOnly(airDate)
	if want == "" {
		return 0
	}
	matched := 0
	for _, ep := range eps {
		if digitsOnly(ep.AirDate) == want {
			if matched != 0 && matched != ep.Number {
				return 0
			}
			matched = ep.Number
		}
	}
	return matched
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func episodeNameCandidates(parsed Parsed, srcPath, seriesTitle string) []string {
	var raw []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		raw = append(raw, s)
		// 段子名/文件名带副标题时（如「吴大人买橘子：半遮面佳人勾心魂」），
		// 额外把分隔符前的主段名作为候选，靠 matchEpisodeByName 的「唯一命中」约束命中分集。
		if i := strings.IndexAny(s, "：:，,;；"); i > 0 {
			if p := strings.TrimSpace(s[:i]); len([]rune(p)) >= 4 {
				raw = append(raw, p)
			}
		}
	}
	add(parsed.Segment)
	if parsed.Title != "" && normalizeForMatch(parsed.Title) != normalizeForMatch(seriesTitle) {
		add(parsed.Title)
	}
	// 父目录名也作为段子名候选（如 S02/水浒之宋江/...），但跳过季目录/待整理目录。
	for _, d := range parsed.ParentDirs {
		if seasonFromDir(d) > 0 || isInboxLikeDir(d) {
			continue
		}
		add(d)
	}
	// 去掉后缀后的文件名本身（有些文件名解析后 Title 被截断，但完整文件名含段子名）
	base := path.Base(strings.ReplaceAll(srcPath, "\\", "/"))
	stem := strings.TrimSuffix(base, path.Ext(base))
	stem = episodeRe.ReplaceAllString(stem, " ")
	stem = qualityRe.ReplaceAllString(stem, " ")
	stem = cnSeasonRe.ReplaceAllString(stem, " ")
	stem = dateTokenRe.ReplaceAllString(stem, " ")
	if t := cleanText(stem); t != "" && normalizeForMatch(t) != normalizeForMatch(seriesTitle) {
		add(t)
	}

	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		n := normalizeForMatch(s)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return len([]rune(out[i])) > len([]rune(out[j]))
	})
	return out
}

func matchEpisodeByName(eps []Episode, candidates []string) int {
	normEps := make([]string, len(eps))
	for i, ep := range eps {
		normEps[i] = normalizeForMatch(ep.Name)
	}
	// 1) 归一化后完全相等（唯一命中）
	for _, cand := range candidates {
		nc := normalizeForMatch(cand)
		if nc == "" {
			continue
		}
		num := 0
		for i, ep := range eps {
			if normEps[i] == nc {
				if num != 0 && num != ep.Number {
					num = -1
					break
				}
				num = ep.Number
			}
		}
		if num > 0 {
			return num
		}
	}
	// 2) 归一化后包含（唯一命中；候选按长度降序，优先更具体的段子名）
	for _, cand := range candidates {
		nc := normalizeForMatch(cand)
		if nc == "" {
			continue
		}
		nums := map[int]bool{}
		for i, ep := range eps {
			ne := normEps[i]
			if ne == "" {
				continue
			}
			if strings.Contains(ne, nc) || (len(ne) > 0 && strings.Contains(nc, ne)) {
				nums[ep.Number] = true
			}
		}
		if len(nums) == 1 {
			for n := range nums {
				return n
			}
		}
	}
	return 0
}

var parenGroupRe = regexp.MustCompile(`\(([^)]*)\)`)

// normalizeForMatch 归一化用于集名比对：全半角折叠、小写、去所有空白、括号内中文序号转数字。
func normalizeForMatch(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\u3000':
			b.WriteRune(' ')
		case r >= '\uFF01' && r <= '\uFF5E':
			b.WriteRune(r - 0xFEE0)
		default:
			b.WriteRune(r)
		}
	}
	s = strings.ToLower(b.String())
	var nb strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		nb.WriteRune(r)
	}
	s = nb.String()
	return parenGroupRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimSuffix(strings.TrimPrefix(m, "("), ")")
		if inner == "" {
			return m
		}
		if n := cnNumber(inner); n > 0 {
			return "(" + strconv.Itoa(n) + ")"
		}
		return m
	})
}
