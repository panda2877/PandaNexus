package organize

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

func TestParseName(t *testing.T) {
	cases := []struct {
		name    string
		want    Parsed
		wantErr bool
	}{
		{
			name: "星际穿越.2014.1080p.BluRay.mkv",
			want: Parsed{Title: "星际穿越", Year: 2014, Quality: "1080p", Kind: KindMovie},
		},
		{
			name: "The.Matrix.1999.1080p.mkv",
			want: Parsed{Title: "The Matrix", Year: 1999, Quality: "1080p", Kind: KindMovie},
		},
		{
			name: "三体.S01E03.1080p.WEB-DL.mkv",
			want: Parsed{Title: "三体", Season: 1, Episode: 3, Quality: "1080p", Kind: KindSeries},
		},
		{
			name: "坑王驾到 S02E0101 1080p.WEB-DL.H264.AAC.mp4",
			want: Parsed{Title: "坑王驾到", Season: 2, Episode: 101, Quality: "1080p", Kind: KindSeries},
		},
		{
			name: "[字幕组] 某剧 (2023) S02E11 720p.mp4",
			want: Parsed{Title: "某剧", Year: 2023, Season: 2, Episode: 11, Quality: "720p", Kind: KindSeries},
		},
		{
			name: "漫长的季节 (2023).mkv",
			want: Parsed{Title: "漫长的季节", Year: 2023, Kind: KindMovie},
		},
		{
			name: "坑王驾到第4季(20191005)人间正道（四）再遇有缘人.mp4",
			want: Parsed{Title: "坑王驾到", Season: 4, AirDate: "2019-10-05", Segment: "人间正道（四）再遇有缘人", Kind: KindSeries},
		},
		{
			name: "天残岭（七）.mp4",
			want: Parsed{Title: "天残岭（七）", Kind: KindMovie},
		},
		{
			name: "待整理/S02/水浒之宋江/水浒之宋江（十八）.mp4",
			want: Parsed{Title: "水浒之宋江（十八）", Season: 2, Kind: KindSeries},
		},
		{
			name: "待整理/S03/水浒之宋江/01.mp4",
			want: Parsed{Title: "水浒之宋江", Season: 3, Kind: KindSeries},
		},
		{name: "某片.strm", wantErr: true},
		{name: "某片.nfo", wantErr: true},
		{name: "2014.mkv", wantErr: true},
		{name: "S01E01.mkv", wantErr: true},
	}
	for _, c := range cases {
		got, err := ParseName(c.name)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseName(%q) 期望失败，得到 %+v", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseName(%q) 意外失败: %v", c.name, err)
			continue
		}
		if got.Title != c.want.Title || got.Year != c.want.Year ||
			got.Season != c.want.Season || got.Episode != c.want.Episode ||
			got.Quality != c.want.Quality || got.Kind != c.want.Kind ||
			got.AirDate != c.want.AirDate || got.Segment != c.want.Segment {
			t.Errorf("ParseName(%q) = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestClassifyRules(t *testing.T) {
	rs := DefaultRules()
	if len(rs.Rules) != 10 {
		t.Fatalf("DefaultRules 应有 10 条 U-6 规则，实际 %d", len(rs.Rules))
	}
	cases := []struct {
		name string
		meta Meta
		want string
	}{
		{"综艺", Meta{Kind: "series", Language: "zh", Genres: []string{"脱口秀"}}, "综艺"},
		{"动画电影", Meta{Kind: "movie", Language: "zh", Genres: []string{"动画"}}, "动画电影"},
		{"国漫", Meta{Kind: "series", Language: "zh", Genres: []string{"动画"}}, "国漫"},
		{"日番", Meta{Kind: "series", Language: "ja", Genres: []string{"Animation"}}, "日番"},
		{"欧美漫", Meta{Kind: "series", Language: "en", Genres: []string{"动画"}}, "欧美漫"},
		{"国产剧", Meta{Kind: "series", Language: "zh", Country: "CN"}, "国产剧"},
		{"日韩剧", Meta{Kind: "series", Language: "ko"}, "日韩剧"},
		{"欧美剧", Meta{Kind: "series", Language: "en", Country: "US"}, "欧美剧"},
		{"华语电影", Meta{Kind: "movie", Language: "zh", Country: "CN"}, "华语电影"},
		{"外语电影", Meta{Kind: "movie", Language: "en", Country: "US"}, "外语电影"},
		{"无 kind 不误命中", Meta{Language: "zh", Country: "CN"}, DefaultCategory},
	}
	for _, c := range cases {
		if got, _ := rs.Classify(c.meta); got != c.want {
			t.Errorf("%s 命中 = %q, want %q", c.name, got, c.want)
		}
	}
	if got, _ := rs.Classify(Meta{Kind: "movie", Language: "zh", Genres: []string{"动画", "剧情"}}); got != "动画电影" {
		t.Errorf("动画电影优先于华语电影，得到 %q", got)
	}

	onlyDeclared, onlyActual := rs.CompareCategories([]string{"国产剧", "综艺", "未分类"})
	if len(onlyActual) != 1 || onlyActual[0] != "未分类" {
		t.Errorf("onlyActual = %v", onlyActual)
	}
	if len(onlyDeclared) == 0 {
		t.Errorf("应有声明未产出的目录")
	}
}

func TestWeightsAndKindGate(t *testing.T) {
	w := DefaultWeights()
	if w.Contains != 0.45 || w.YearMismatch != -0.6 {
		t.Fatalf("默认权重不符: %+v", w)
	}
	// movie 年份冲突：exact 1.0 - 0.6 = 0.4 < 0.5
	sc := scoreCandidateW(Candidate{Kind: KindMovie, Title: "星际穿越", Year: 2015}, Parsed{Kind: KindMovie, Title: "星际穿越", Year: 2014}, w)
	if math.Abs(sc-0.4) > 1e-9 {
		t.Errorf("movie 年份冲突分 = %v, want 0.4", sc)
	}
	// series 不扣年份
	sc = scoreCandidateW(Candidate{Kind: KindSeries, Title: "坑王驾到", Year: 2016}, Parsed{Kind: KindSeries, Title: "坑王驾到", Year: 2019}, w)
	if math.Abs(sc-1.0) > 1e-9 {
		t.Errorf("series 不扣年份，分 = %v, want 1.0", sc)
	}
	// contains 0.45 < 阈值 0.5
	sc = scoreCandidateW(Candidate{Kind: KindSeries, Title: "宰相刘罗锅"}, Parsed{Kind: KindSeries, Title: "刘罗锅"}, w)
	if math.Abs(sc-0.45) > 1e-9 {
		t.Errorf("contains 分 = %v, want 0.45", sc)
	}
	// 外部 Score 封顶 0.3
	sc = scoreCandidateW(Candidate{Kind: KindMovie, Title: "星际穿越", Year: 2014, Score: 10}, Parsed{Kind: KindMovie, Title: "星际穿越", Year: 2014}, w)
	if math.Abs(sc-1.5) > 1e-9 {
		t.Errorf("Score 封顶后分 = %v, want 1.5", sc)
	}
	// Kind 双查短名闸门：无年份/季/集的短标题不跨 kind
	sc = scoreCandidateW(Candidate{Kind: KindMovie, Title: "封神"}, Parsed{Kind: KindSeries, Title: "封神"}, w)
	if sc > -1e8 {
		t.Errorf("短名跨 kind 应被闸门拦截，得到 %v", sc)
	}
	// 有年份时不触发短名闸门（允许正常按年份区分）
	sc = scoreCandidateW(Candidate{Kind: KindMovie, Title: "封神", Year: 2023}, Parsed{Kind: KindSeries, Title: "封神", Year: 2023}, w)
	if sc <= -1e8 {
		t.Errorf("带年份不应被短名闸门拦截，得到 %v", sc)
	}
}

type fakeSearcher struct {
	cands    map[string][]Candidate
	calls    []string
	details  map[int64]Candidate
	episodes map[int64]map[int][]Episode
}

func (f *fakeSearcher) Search(_ context.Context, query string, year int, kind string) ([]Candidate, error) {
	f.calls = append(f.calls, query)
	return f.cands[query], nil
}

func (f *fakeSearcher) Detail(_ context.Context, tmdbID int64, kind string) (Candidate, error) {
	if c, ok := f.details[tmdbID]; ok {
		return c, nil
	}
	return Candidate{}, os.ErrNotExist
}

func (f *fakeSearcher) ListEpisodes(_ context.Context, tmdbID int64, season int) ([]Episode, error) {
	if bySeason, ok := f.episodes[tmdbID]; ok {
		return bySeason[season], nil
	}
	return nil, nil
}

func newEnv(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "lib")
	if err := os.MkdirAll(filepath.Join(root, "待整理"), 0o755); err != nil {
		t.Fatal(err)
	}
	return db, root
}

func writeFakeFile(t *testing.T, root, name string) string {
	t.Helper()
	p := filepath.Join(root, "待整理", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOrganizeMovieSeriesAndUnmatched(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	searcher := &fakeSearcher{cands: map[string][]Candidate{
		"星际穿越": {
			{TMDBID: 157336, Kind: KindMovie, Title: "星际穿越", Year: 2014, Language: "en", Country: "US", Genres: []string{"科幻"}},
			{TMDBID: 111, Kind: KindMovie, Title: "别的片子", Year: 2014},
		},
		"三体": {
			{TMDBID: 12345, Kind: KindSeries, Title: "三体", Year: 2023, Language: "zh", Country: "CN", Genres: []string{"科幻"}},
		},
	}}
	svc := NewService(st, searcher, nil, Config{Root: root})

	movieSrc := writeFakeFile(t, root, "星际穿越.2014.1080p.BluRay.mkv")
	movieItemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: "待整理/星际穿越.2014.1080p.BluRay.mkv"})
	movieRes, err := svc.Organize(ctx, movieItemID, filepath.Join("待整理", filepath.Base(movieSrc)))
	if err != nil {
		t.Fatal(err)
	}
	if movieRes.State != StateDone {
		t.Fatalf("电影整理状态 = %q reason=%q", movieRes.State, movieRes.Reason)
	}
	wantMovieRel := "电影/外语电影/星际穿越 (2014) {tmdbid=157336}/星际穿越 (2014) - 1080p.mkv"
	if movieRes.TargetRelPath != wantMovieRel {
		t.Errorf("电影目标路径 = %q, want %q", movieRes.TargetRelPath, wantMovieRel)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(wantMovieRel))); err != nil {
		t.Errorf("目标文件不存在: %v", err)
	}
	mi, _ := st.GetMediaItem(ctx, movieItemID)
	if mi.State != "已整理" || mi.Title != "星际穿越" || mi.Year != 2014 || mi.Category != "外语电影" || mi.TMDBID != 157336 {
		t.Errorf("media_item 未正确推进: %+v", mi)
	}

	// 幂等：同一源路径重复整理 → skipped，不重复移动
	again, err := svc.Organize(ctx, movieItemID, filepath.Join("待整理", filepath.Base(movieSrc)))
	if err != nil {
		t.Fatal(err)
	}
	if again.State != StateDone || again.Reason != "skipped_existing" {
		t.Errorf("重复整理应幂等跳过，得到 state=%q reason=%q", again.State, again.Reason)
	}

	// 剧集
	seriesSrc := writeFakeFile(t, root, "三体.S01E03.1080p.WEB-DL.mkv")
	seriesItemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: "待整理/三体.S01E03.1080p.WEB-DL.mkv"})
	seriesRes, err := svc.Organize(ctx, seriesItemID, filepath.Join("待整理", filepath.Base(seriesSrc)))
	if err != nil {
		t.Fatal(err)
	}
	if seriesRes.State != StateDone {
		t.Fatalf("剧集整理状态 = %q reason=%q", seriesRes.State, seriesRes.Reason)
	}
	wantSeriesRel := "电视剧/国产剧/三体 (2023) {tmdbid=12345}/Season 01/三体 (2023) - S01E03 - 1080p.mkv"
	if seriesRes.TargetRelPath != wantSeriesRel {
		t.Errorf("剧集目标路径 = %q, want %q", seriesRes.TargetRelPath, wantSeriesRel)
	}

	// 未识别：无候选 → 进 未识别/ 目录 + unmatched_item
	unknownSrc := writeFakeFile(t, root, "完全陌生的资源.2020.720p.mkv")
	unknownItemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: "待整理/完全陌生的资源.2020.720p.mkv"})
	unknownRes, err := svc.Organize(ctx, unknownItemID, filepath.Join("待整理", filepath.Base(unknownSrc)))
	if err != nil {
		t.Fatal(err)
	}
	if unknownRes.State != StateUnmatched {
		t.Fatalf("未识别状态 = %q", unknownRes.State)
	}
	if _, err := os.Stat(filepath.Join(root, UnmatchedDir, "完全陌生的资源.2020.720p.mkv")); err != nil {
		t.Errorf("未识别文件未进 未识别/: %v", err)
	}
	n, _ := st.CountUnmatchedItems(ctx)
	if n != 1 {
		t.Errorf("unmatched_item 数量 = %d, want 1", n)
	}
	ui, _ := st.GetMediaItem(ctx, unknownItemID)
	if ui.State != "待识别" {
		t.Errorf("未识别不应推进 media_item 状态: %q", ui.State)
	}
}

func TestOrganizeBindingAndEpisodeMatching(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	searcher := &fakeSearcher{
		details: map[int64]Candidate{
			74747: {TMDBID: 74747, Kind: KindSeries, Title: "坑王驾到", Year: 2016, Language: "zh", Country: "CN", Genres: []string{"脱口秀"}},
		},
		episodes: map[int64]map[int][]Episode{
			74747: {
				4: {
					{Number: 3, Name: "人间正道（四）再遇有缘人", AirDate: "2019-10-12"},
					{Number: 18, Name: "水浒之宋江（十八）", AirDate: "2020-01-01"},
				},
			},
		},
	}
	svc := NewService(st, searcher, nil, Config{
		Root: root,
		SeriesBindings: []SeriesBinding{
			{Path: "S04", TMDBID: 74747, Title: "坑王驾到"},
		},
	})

	// 1) 播出日期命中 S04E03（同时验证 第N季 剥离与 (YYYYMMDD) 不作为 Year）
	relA := filepath.Join("待整理", "S04", "坑王驾到第4季(20191012)人间正道（四）再遇有缘人.mp4")
	writeFakeFile(t, root, filepath.Join("S04", "坑王驾到第4季(20191012)人间正道（四）再遇有缘人.mp4"))
	resA, err := svc.Organize(ctx, 0, relA)
	if err != nil {
		t.Fatal(err)
	}
	if resA.State != StateDone {
		t.Fatalf("绑定整理 A 状态 = %q reason=%q", resA.State, resA.Reason)
	}
	wantA := "电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 04/坑王驾到 (2016) - S04E03.mp4"
	if resA.TargetRelPath != wantA {
		t.Errorf("绑定目标 A = %q, want %q", resA.TargetRelPath, wantA)
	}
	if resA.Parsed.Year != 0 || resA.Parsed.AirDate != "2019-10-12" || resA.Parsed.Season != 4 {
		t.Errorf("解析 A 不符: %+v", resA.Parsed)
	}
	if resA.Match == nil || resA.Match.TMDBID != 74747 {
		t.Errorf("绑定匹配不符: %+v", resA.Match)
	}

	// 2) 集名匹配（去空格/全半角归一）命中 S04E18
	relB := filepath.Join("待整理", "S04", "水浒之宋江", "水浒之宋江（十八）.mp4")
	writeFakeFile(t, root, filepath.Join("S04", "水浒之宋江", "水浒之宋江（十八）.mp4"))
	resB, err := svc.Organize(ctx, 0, relB)
	if err != nil {
		t.Fatal(err)
	}
	if resB.State != StateDone {
		t.Fatalf("绑定整理 B 状态 = %q reason=%q", resB.State, resB.Reason)
	}
	wantB := "电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 04/坑王驾到 (2016) - S04E18.mp4"
	if resB.TargetRelPath != wantB {
		t.Errorf("绑定目标 B = %q, want %q", resB.TargetRelPath, wantB)
	}
	if resB.Parsed.Episode != 18 {
		t.Errorf("集名匹配集号 = %d, want 18", resB.Parsed.Episode)
	}
	if len(searcher.calls) != 0 {
		t.Errorf("父栏目绑定不应走检索，calls=%v", searcher.calls)
	}
}

// TestOrganizeEmitsOnOrganizedAndFillsStrmRelPath 验证 BR-3 整理完成事件与 .strm 路径回填：
// 事件是 BR-4 自动刮削的触发源，回填的路径决定元数据落地目录（与 .strm 同目录）。
func TestOrganizeEmitsOnOrganizedAndFillsStrmRelPath(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	searcher := &fakeSearcher{cands: map[string][]Candidate{
		"星际穿越": {
			{TMDBID: 157336, Kind: KindMovie, Title: "星际穿越", Year: 2014, Language: "en", Country: "US", Genres: []string{"科幻"}},
		},
	}}
	var got []Result
	svc := NewService(st, searcher, nil, Config{Root: root, OnOrganized: func(_ context.Context, res Result) {
		got = append(got, res)
	}})

	src := writeFakeFile(t, root, "星际穿越.2014.1080p.BluRay.mkv")
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: "待整理/星际穿越.2014.1080p.BluRay.mkv"})
	if _, err := svc.Organize(ctx, itemID, filepath.Join("待整理", filepath.Base(src))); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("整理完成事件应触发一次，得到 %d", len(got))
	}
	if !strings.HasSuffix(got[0].StrmRelPath, ".strm") {
		t.Errorf("事件应带 .strm 相对路径，得到 %q", got[0].StrmRelPath)
	}
	mi, err := st.GetMediaItem(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if mi.StrmRelPath != got[0].StrmRelPath {
		t.Errorf("media_item.strm_rel_path = %q, want %q", mi.StrmRelPath, got[0].StrmRelPath)
	}
}

func TestOrganizeSkippedWhenTargetExists(t *testing.T) {
	ctx := context.Background()
	st, root := newEnv(t)
	searcher := &fakeSearcher{cands: map[string][]Candidate{
		"星际穿越": {{TMDBID: 157336, Kind: KindMovie, Title: "星际穿越", Year: 2014}},
	}}
	svc := NewService(st, searcher, nil, Config{Root: root})
	src := writeFakeFile(t, root, "星际穿越.2014.1080p.mkv")
	// 预先放一个同名目标文件
	dst := filepath.Join(root, "电影", "外语电影", "星际穿越 (2014) {tmdbid=157336}", "星际穿越 (2014) - 1080p.mkv")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Organize(ctx, 0, filepath.Join("待整理", filepath.Base(src)))
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone || res.Reason != "skipped_existing" {
		t.Errorf("目标已存在应 skipped：state=%q reason=%q", res.State, res.Reason)
	}
	b, _ := os.ReadFile(dst)
	if string(b) != "existing" {
		t.Errorf("目标已存在时不得覆盖，内容=%q", b)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("skipped 时源文件应保持原位: %v", err)
	}
}

func TestMatchEpisodeByName_PrefixCandidate(t *testing.T) {
	eps := []Episode{
		{Number: 4, Name: "一枝红杏（二）：行苟且红杏出墙来"},
		{Number: 5, Name: "吴大人买橘子（一）一念入魔千金散 万事到"},
		{Number: 6, Name: "吴大人买橘子（二）别样心思藏玄机"},
	}
	// 有两个 吴大人买橘子 分集时不应命中（唯一性约束）
	if n := matchEpisodeByName(eps[:3], episodeNameCandidates(Parsed{Segment: "吴大人买橘子：半遮面佳人勾心魂"}, "待整理/S04/x.mp4", "坑王驾到")); n != 0 {
		t.Fatalf("多集命中应返回 0，得到 %d", n)
	}
	// 仅剩 E5 唯一命中时应命中 5
	if n := matchEpisodeByName([]Episode{eps[1], {Number: 4, Name: "一枝红杏（二）：行苟且红杏出墙来"}}, episodeNameCandidates(Parsed{Segment: "吴大人买橘子：半遮面佳人勾心魂"}, "待整理/S04/x.mp4", "坑王驾到")); n != 5 {
		t.Fatalf("前缀候选唯一命中应返回 5，得到 %d", n)
	}
}
