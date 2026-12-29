package organize

import (
	"context"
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
			name: "[字幕组] 某剧 (2023) S02E11 720p.mp4",
			want: Parsed{Title: "某剧", Year: 2023, Season: 2, Episode: 11, Quality: "720p", Kind: KindSeries},
		},
		{
			name: "漫长的季节 (2023).mkv",
			want: Parsed{Title: "漫长的季节", Year: 2023, Kind: KindMovie},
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
			got.Quality != c.want.Quality || got.Kind != c.want.Kind {
			t.Errorf("ParseName(%q) = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestClassifyRules(t *testing.T) {
	rs := DefaultRules()
	if got, _ := rs.Classify(Meta{Language: "zh", Country: "CN"}); got != "华语" {
		t.Errorf("华语命中 = %q", got)
	}
	if got, _ := rs.Classify(Meta{Language: "zh", Country: "CN", Genres: []string{"动画"}}); got != "华语动画" {
		t.Errorf("华语动画命中 = %q", got)
	}
	if got, _ := rs.Classify(Meta{Language: "en", Country: "US"}); got != "欧美" {
		t.Errorf("欧美命中 = %q", got)
	}
	if got, _ := rs.Classify(Meta{Language: "ja"}); got != "日韩" {
		t.Errorf("日韩命中 = %q", got)
	}
	if got, _ := rs.Classify(Meta{Language: "th"}); got != DefaultCategory {
		t.Errorf("默认 = %q", got)
	}

	onlyDeclared, onlyActual := rs.CompareCategories([]string{"华语", "华语动画", "未分类"})
	if len(onlyActual) != 1 || onlyActual[0] != "未分类" {
		t.Errorf("onlyActual = %v", onlyActual)
	}
	if len(onlyDeclared) == 0 {
		t.Errorf("应有声明未产出的目录")
	}
}

type fakeSearcher struct {
	cands map[string][]Candidate
	calls []string
}

func (f *fakeSearcher) Search(_ context.Context, query string, year int, kind string) ([]Candidate, error) {
	f.calls = append(f.calls, query)
	return f.cands[query], nil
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
	wantMovieRel := "电影/欧美/星际穿越 (2014)/星际穿越 (2014) - 1080p.mkv"
	if movieRes.TargetRelPath != wantMovieRel {
		t.Errorf("电影目标路径 = %q, want %q", movieRes.TargetRelPath, wantMovieRel)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(wantMovieRel))); err != nil {
		t.Errorf("目标文件不存在: %v", err)
	}
	mi, _ := st.GetMediaItem(ctx, movieItemID)
	if mi.State != "已整理" || mi.Title != "星际穿越" || mi.Year != 2014 || mi.Category != "欧美" || mi.TMDBID != 157336 {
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
	wantSeriesRel := "剧集/华语/三体 (2023)/Season 01/三体 (2023) - S01E03 - 1080p.mkv"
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
	dst := filepath.Join(root, "电影", "未分类", "星际穿越 (2014)", "星际穿越 (2014) - 1080p.mkv")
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
