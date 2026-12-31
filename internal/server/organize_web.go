// organize_web.go BR-3 整理与分类 SSR 页面（/organize）与表单提交处理。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"pandanexus/internal/organize"
	"pandanexus/internal/store"
)

func init() {
	addPage("organize", `<h1>整理与分类</h1>
<p class="sub">BR-3：待整理目录扫描 → 解析 → TMDB 匹配 → 分类规则 → 移动重命名；未识别条目可人工重匹配。</p>
{{if .Msg}}<p class="ok">{{.Msg}}</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}

<div class="grid" style="margin-top:14px">
  <div class="card"><div class="sub">待整理</div><div class="big">{{.Ov.PendingCount}}</div><div class="sub">{{.Ov.InboxDir}}</div></div>
  <div class="card"><div class="sub">未识别</div><div class="big">{{.Ov.UnmatchedCount}}</div><div class="sub">需人工重匹配</div></div>
  <div class="card"><div class="sub">已整理</div><div class="big">{{.Ov.OrganizedCount}}</div><div class="sub">媒体条目</div></div>
  <div class="card"><div class="sub">规则 / 阈值</div><div class="big">{{.Ov.RulesCount}} / {{printf "%.2f" .Ov.Threshold}}</div><div class="sub">分类规则条数 / 匹配阈值</div></div>
</div>

<div class="card">
  <form class="inline" method="post" action="/organize/scan"><button>立即扫描</button></form>
  <span class="sub"> 扫描待整理目录并逐个整理（常驻循环按配置间隔兜底）。</span>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">待整理</h3>
  {{if .Ov.Pending}}
  <table><tr><th>路径</th><th>文件名</th></tr>
  {{range .Ov.Pending}}<tr><td><code>{{.Path}}</code></td><td>{{.Name}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">待整理目录为空。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">未识别</h3>
  {{if .Ov.Unmatched}}
  <table><tr><th>文件名</th><th>原因</th><th>状态</th><th>重匹配</th></tr>
  {{range .Ov.Unmatched}}
  <tr>
    <td><code>{{.FileName}}</code><div class="sub">{{.SrcPath}}</div></td>
    <td>{{.Reason}}</td>
    <td>{{if eq .State "open"}}<span class="warn">{{.State}}</span>{{else}}<span class="ok">{{.State}}</span>{{end}}</td>
    <td>
      <form class="inline" method="get" action="/organize">
        <input type="hidden" name="rematch" value="{{.ID}}">
        <input type="text" name="q" placeholder="片名" size="10">
        <input type="text" name="imdb" placeholder="tt1234567" size="10">
        <input type="text" name="year" placeholder="年份" size="4">
        <select name="kind"><option value="">自动</option><option value="movie">电影</option><option value="series">剧集</option></select>
        <button>检索候选</button>
      </form>
    </td>
  </tr>
  {{end}}
  </table>
  {{else}}<p class="sub">暂无未识别条目。</p>{{end}}
</div>

{{if gt .RematchID 0}}
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">重匹配候选（未识别 #{{.RematchID}}）</h3>
  <form class="inline" method="get" action="/organize">
    <input type="hidden" name="rematch" value="{{.RematchID}}">
    片名 <input type="text" name="q" value="{{.RematchQuery}}" size="14">
    IMDb <input type="text" name="imdb" value="{{.RematchIMDB}}" placeholder="tt1234567" size="12">
    年份 <input type="text" name="year" value="{{if .RematchYear}}{{.RematchYear}}{{end}}" size="4">
    类型 <select name="kind">
      <option value="" {{if eq .RematchKind ""}}selected{{end}}>自动</option>
      <option value="movie" {{if eq .RematchKind "movie"}}selected{{end}}>电影</option>
      <option value="series" {{if eq .RematchKind "series"}}selected{{end}}>剧集</option>
    </select>
    <button>重新检索</button>
  </form>
  {{if .Candidates}}
  <table style="margin-top:10px"><tr><th>标题</th><th>原题</th><th>年份</th><th>类型</th><th>语言</th><th>国家</th><th>评分</th><th></th></tr>
  {{range .Candidates}}
  <tr>
    <td>{{.Title}}</td><td>{{.OriginalTitle}}</td><td>{{.Year}}</td><td>{{.Kind}}</td>
    <td>{{.Language}}</td><td>{{.Country}}</td><td>{{printf "%.2f" .Score}}</td>
    <td>
      <form class="inline" method="post" action="/organize/rematch">
        <input type="hidden" name="unmatched_id" value="{{$.RematchID}}">
        <input type="hidden" name="title" value="{{.Title}}">
        <input type="hidden" name="original_title" value="{{.OriginalTitle}}">
        <input type="hidden" name="tmdb_id" value="{{.TMDBID}}">
        <input type="hidden" name="kind" value="{{.Kind}}">
        <input type="hidden" name="year" value="{{.Year}}">
        <input type="hidden" name="language" value="{{.Language}}">
        <input type="hidden" name="country" value="{{.Country}}">
        <input type="hidden" name="genres" value="{{.GenresCSV}}">
        <input type="hidden" name="score" value="{{.Score}}">
        <button>选用</button>
      </form>
    </td>
  </tr>
  {{end}}
  </table>
  {{else}}<p class="sub">没有候选：请调整片名/IMDb ID 后重新检索。</p>{{end}}
</div>
{{end}}

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">已整理（最近）</h3>
  {{if .Ov.OrganizedRecent}}
  <table><tr><th>源路径</th><th>目标路径</th><th>TMDB</th><th>时间</th></tr>
  {{range .Ov.OrganizedRecent}}<tr><td><code>{{.SrcPath}}</code></td><td><code>{{.TargetPath}}</code></td><td>{{.TMDBID}}</td><td class="sub">{{.UpdatedAt}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">暂无已整理条目。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">分类对照（规则声明 vs 实际产出）</h3>
  <div class="grid">
    <div>
      <div class="sub">仅规则声明（未产出）</div>
      {{if .OnlyDeclared}}<ul>{{range .OnlyDeclared}}<li>{{.}}</li>{{end}}</ul>{{else}}<p class="sub">（无）</p>{{end}}
    </div>
    <div>
      <div class="sub">仅实际产出（未声明）</div>
      {{if .OnlyActual}}<ul>{{range .OnlyActual}}<li>{{.}}</li>{{end}}</ul>{{else}}<p class="sub">（无）</p>{{end}}
    </div>
  </div>
  <p class="sub">已声明：{{range $i, $c := .Declared}}{{if $i}}、{{end}}{{$c}}{{else}}（无）{{end}}</p>
  <p class="sub">实际产出：{{range $i, $c := .Actual}}{{if $i}}、{{end}}{{$c}}{{else}}（无）{{end}}</p>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">分类规则</h3>
  <p class="sub">按顺序匹配，首个命中生效；JSON 形如 {"rules":[{"name":"..","when":{"language":["zh"],"country":["CN"],"genre":["动画"],"year_from":2000,"year_to":2030},"target":"华语"}]}。</p>
  <form method="post" action="/organize/rules">
    <textarea name="rules" rows="16" style="width:100%;font-family:monospace">{{.RulesJSON}}</textarea>
    <p><button>保存规则</button></p>
  </form>
</div>`)
}

type organizeCandidateView struct {
	Title         string
	OriginalTitle string
	TMDBID        int64
	Kind          string
	Year          int
	Language      string
	Country       string
	Genres        []string
	GenresCSV     string
	Score         float64
}

// organizeRuleRow 是分类规则的结构化展示行（仅 SSR 视图使用）。
type organizeRuleRow struct {
	Seq        int
	Name       string
	Kind       string
	Conditions string
	Target     string
}

type organizeView struct {
	Msg          string
	Err          string
	Ov           organize.Overview
	RulesJSON    string
	RuleItems    []organizeRuleRow
	Declared     []string
	Actual       []string
	OnlyDeclared []string
	OnlyActual   []string
	RematchID    int64
	RematchQuery string
	RematchIMDB  string
	RematchYear  int
	RematchKind  string
	Candidates   []organizeCandidateView
}

func candidateToView(sc organize.ScoredCandidate) organizeCandidateView {
	return organizeCandidateView{
		Title:         sc.Title,
		OriginalTitle: sc.OriginalTitle,
		TMDBID:        sc.TMDBID,
		Kind:          sc.Kind,
		Year:          sc.Year,
		Language:      sc.Language,
		Country:       sc.Country,
		Genres:        sc.Genres,
		GenresCSV:     strings.Join(sc.Genres, ","),
		Score:         sc.Score,
	}
}

func organizeRuleRows(rs organize.RuleSet) []organizeRuleRow {
	rows := make([]organizeRuleRow, 0, len(rs.Rules))
	for i, r := range rs.Rules {
		kind := strings.Join(r.When.Kind, ",")
		if kind == "" {
			kind = "全部"
		}
		var conds []string
		if len(r.When.Language) > 0 {
			conds = append(conds, "语言:"+strings.Join(r.When.Language, ","))
		}
		if len(r.When.Country) > 0 {
			conds = append(conds, "地区:"+strings.Join(r.When.Country, ","))
		}
		if len(r.When.Genre) > 0 {
			conds = append(conds, "类型:"+strings.Join(r.When.Genre, ","))
		}
		if r.When.YearFrom > 0 || r.When.YearTo > 0 {
			conds = append(conds, fmt.Sprintf("年份:%d-%d", r.When.YearFrom, r.When.YearTo))
		}
		condText := strings.Join(conds, "；")
		if condText == "" {
			condText = "不限（兜底）"
		}
		rows = append(rows, organizeRuleRow{
			Seq: i + 1, Name: r.Name, Kind: kind, Conditions: condText, Target: r.Target,
		})
	}
	return rows
}

// organizeViewFor 构造页面视图；rulesOverride 非空时用于失败回显用户输入的规则 JSON。
func (s *Server) organizeViewFor(r *http.Request, rulesOverride string) organizeView {
	ctx := r.Context()
	q := r.URL.Query()
	v := organizeView{
		Msg:          q.Get("msg"),
		Err:          q.Get("err"),
		Declared:     []string{},
		Actual:       []string{},
		OnlyDeclared: []string{},
		OnlyActual:   []string{},
		RulesJSON:    "{}",
	}
	svc := s.Organize()
	if svc == nil {
		v.Err = "整理服务未配置"
		return v
	}
	ov, err := svc.Overview(ctx)
	if err != nil && v.Err == "" {
		v.Err = "概览加载失败: " + err.Error()
	}
	if ov.Pending == nil {
		ov.Pending = []organize.InboxEntry{}
	}
	if ov.Unmatched == nil {
		ov.Unmatched = []store.UnmatchedItem{}
	}
	if ov.OrganizedRecent == nil {
		ov.OrganizedRecent = []store.OrganizeTask{}
	}
	v.Ov = ov
	if ov.OnlyDeclared != nil {
		v.OnlyDeclared = ov.OnlyDeclared
	}
	if ov.OnlyActual != nil {
		v.OnlyActual = ov.OnlyActual
	}

	rs := svc.Rules(ctx)
	if rulesOverride != "" {
		v.RulesJSON = rulesOverride
	} else if b, merr := json.MarshalIndent(rs, "", "  "); merr == nil {
		v.RulesJSON = string(b)
	}
	v.RuleItems = organizeRuleRows(rs)
	if declared := rs.DeclaredTargets(); declared != nil {
		v.Declared = declared
	}
	if s.st != nil {
		if actual, aerr := s.st.ListMediaItemCategories(ctx); aerr == nil && actual != nil {
			v.Actual = actual
		}
	}

	// 重匹配候选列表（GET /organize?rematch=<id>&q=&imdb=&year=&kind=）
	if raw := strings.TrimSpace(q.Get("rematch")); raw != "" {
		id, perr := strconv.ParseInt(raw, 10, 64)
		if perr == nil && id > 0 {
			v.RematchID = id
			v.RematchQuery = strings.TrimSpace(q.Get("q"))
			v.RematchIMDB = strings.TrimSpace(q.Get("imdb"))
			if y, yerr := strconv.Atoi(strings.TrimSpace(q.Get("year"))); yerr == nil {
				v.RematchYear = y
			}
			v.RematchKind = strings.TrimSpace(q.Get("kind"))
			if v.RematchQuery != "" || v.RematchIMDB != "" {
				cands, cerr := svc.Candidates(ctx, organize.RematchOptions{
					Query:  v.RematchQuery,
					IMDbID: v.RematchIMDB,
					Year:   v.RematchYear,
					Kind:   v.RematchKind,
				})
				if cerr != nil {
					if v.Err == "" {
						v.Err = "候选检索失败: " + cerr.Error()
					} else {
						v.Err += "；候选检索失败: " + cerr.Error()
					}
				} else {
					for _, c := range cands {
						v.Candidates = append(v.Candidates, candidateToView(c))
					}
				}
			}
		}
	}
	return v
}

// GET /organize
func (s *Server) handleOrganizePage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "organize", "organize", "整理", s.organizeViewFor(r, ""))
}

func redirectOrganize(w http.ResponseWriter, r *http.Request, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	loc := "/organize"
	if enc := q.Encode(); enc != "" {
		loc += "?" + enc
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// POST /organize/scan
func (s *Server) handleOrganizeScanPage(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		redirectOrganize(w, r, "", "整理服务未配置")
		return
	}
	results, err := svc.Scan(r.Context())
	if err != nil {
		redirectOrganize(w, r, "", "扫描失败: "+err.Error())
		return
	}
	var done, unmatched, failed int
	for _, res := range results {
		switch res.State {
		case organize.StateDone:
			done++
		case organize.StateUnmatched:
			unmatched++
		default:
			failed++
		}
	}
	msg := fmt.Sprintf("扫描完成：共 %d 个文件（已整理 %d，未识别 %d，失败 %d）", len(results), done, unmatched, failed)
	redirectOrganize(w, r, msg, "")
}

// parseRuleSetJSON 解析规则表 JSON：支持 {"rules":[...]} 对象或直接 [... ] 数组。
func parseRuleSetJSON(raw string) (organize.RuleSet, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return organize.RuleSet{}, errors.New("规则 JSON 为空")
	}
	if strings.HasPrefix(raw, "[") {
		var rules []organize.Rule
		if err := json.Unmarshal([]byte(raw), &rules); err != nil {
			return organize.RuleSet{}, err
		}
		return organize.RuleSet{Rules: rules}, nil
	}
	var rs organize.RuleSet
	if err := json.Unmarshal([]byte(raw), &rs); err != nil {
		return organize.RuleSet{}, err
	}
	return rs, nil
}

// POST /organize/rules
func (s *Server) handleOrganizeRulesPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	raw := strings.TrimSpace(r.FormValue("rules"))
	svc := s.Organize()
	if svc == nil {
		v := s.organizeViewFor(r, raw)
		v.Err = "整理服务未配置"
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "organize", "organize", "整理", v)
		return
	}
	rs, err := parseRuleSetJSON(raw)
	if err != nil {
		v := s.organizeViewFor(r, raw)
		v.Err = "规则校验失败: JSON 解析错误: " + err.Error()
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "organize", "organize", "整理", v)
		return
	}
	if err := svc.SetRules(r.Context(), rs); err != nil {
		v := s.organizeViewFor(r, raw)
		v.Err = "规则校验失败: " + err.Error()
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "organize", "organize", "整理", v)
		return
	}
	redirectOrganize(w, r, fmt.Sprintf("分类规则已保存（共 %d 条）", len(rs.Rules)), "")
}

// rematchOptionsFromForm 从表单构造重匹配输入：candidate_json > 候选字段（title/tmdb_id/...） > 检索词（query/q、imdb_id/imdb）。
func rematchOptionsFromForm(r *http.Request) (organize.RematchOptions, error) {
	form := r.PostForm
	if candJSON := strings.TrimSpace(form.Get("candidate_json")); candJSON != "" {
		var c organize.Candidate
		if err := json.Unmarshal([]byte(candJSON), &c); err != nil {
			return organize.RematchOptions{}, fmt.Errorf("候选 JSON 解析失败: %v", err)
		}
		if strings.TrimSpace(c.Title) == "" && c.TMDBID == 0 {
			return organize.RematchOptions{}, errors.New("候选缺少 title/tmdb_id")
		}
		return organize.RematchOptions{Candidate: &c}, nil
	}
	title := strings.TrimSpace(form.Get("title"))
	tmdbRaw := strings.TrimSpace(form.Get("tmdb_id"))
	if title != "" || tmdbRaw != "" {
		var tmdbID int64
		if tmdbRaw != "" {
			v, err := strconv.ParseInt(tmdbRaw, 10, 64)
			if err != nil {
				return organize.RematchOptions{}, fmt.Errorf("tmdb_id 非法: %v", err)
			}
			tmdbID = v
		}
		var year int
		if yraw := strings.TrimSpace(form.Get("year")); yraw != "" {
			v, err := strconv.Atoi(yraw)
			if err != nil {
				return organize.RematchOptions{}, fmt.Errorf("year 非法: %v", err)
			}
			year = v
		}
		genresRaw := strings.TrimSpace(form.Get("genres"))
		if genresRaw == "" {
			genresRaw = strings.TrimSpace(form.Get("genre"))
		}
		var genres []string
		for _, g := range strings.Split(genresRaw, ",") {
			if g = strings.TrimSpace(g); g != "" {
				genres = append(genres, g)
			}
		}
		var score float64
		if sraw := strings.TrimSpace(form.Get("score")); sraw != "" {
			score, _ = strconv.ParseFloat(sraw, 64)
		}
		c := organize.Candidate{
			TMDBID:        tmdbID,
			Kind:          strings.TrimSpace(form.Get("kind")),
			Title:         title,
			OriginalTitle: strings.TrimSpace(form.Get("original_title")),
			Year:          year,
			Language:      strings.TrimSpace(form.Get("language")),
			Country:       strings.TrimSpace(form.Get("country")),
			Genres:        genres,
			Overview:      strings.TrimSpace(form.Get("overview")),
			Score:         score,
		}
		if c.Kind == "" {
			c.Kind = organize.KindMovie
		}
		return organize.RematchOptions{Candidate: &c}, nil
	}
	query := strings.TrimSpace(form.Get("query"))
	if query == "" {
		query = strings.TrimSpace(form.Get("q"))
	}
	imdb := strings.TrimSpace(form.Get("imdb_id"))
	if imdb == "" {
		imdb = strings.TrimSpace(form.Get("imdb"))
	}
	var year int
	if yraw := strings.TrimSpace(form.Get("year")); yraw != "" {
		v, err := strconv.Atoi(yraw)
		if err != nil {
			return organize.RematchOptions{}, fmt.Errorf("year 非法: %v", err)
		}
		year = v
	}
	if query == "" && imdb == "" {
		return organize.RematchOptions{}, errors.New("缺少检索词（片名或 IMDb ID）")
	}
	return organize.RematchOptions{
		Query:  query,
		IMDbID: imdb,
		Year:   year,
		Kind:   strings.TrimSpace(form.Get("kind")),
	}, nil
}

// POST /organize/rematch
func (s *Server) handleOrganizeRematchPage(w http.ResponseWriter, r *http.Request) {
	svc := s.Organize()
	if svc == nil {
		redirectOrganize(w, r, "", "整理服务未配置")
		return
	}
	_ = r.ParseForm()
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("unmatched_id")), 10, 64)
	if err != nil || id <= 0 {
		redirectOrganize(w, r, "", "缺少有效的 unmatched_id")
		return
	}
	opt, err := rematchOptionsFromForm(r)
	if err != nil {
		q := url.Values{"rematch": {strconv.FormatInt(id, 10)}, "err": {err.Error()}}
		http.Redirect(w, r, "/organize?"+q.Encode(), http.StatusSeeOther)
		return
	}
	res, err := svc.Rematch(r.Context(), id, opt)
	if err != nil {
		q := url.Values{"rematch": {strconv.FormatInt(id, 10)}, "err": {err.Error()}}
		if opt.Query != "" {
			q.Set("q", opt.Query)
		}
		if opt.IMDbID != "" {
			q.Set("imdb", opt.IMDbID)
		}
		if opt.Year > 0 {
			q.Set("year", strconv.Itoa(opt.Year))
		}
		if opt.Kind != "" {
			q.Set("kind", opt.Kind)
		}
		http.Redirect(w, r, "/organize?"+q.Encode(), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("重匹配完成：%s（分类 %s）", res.TargetRelPath, res.Category)
	if res.TargetRelPath == "" {
		msg = fmt.Sprintf("重匹配结束：状态 %s %s", res.State, res.Reason)
	}
	redirectOrganize(w, r, msg, "")
}
