package metadata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pandanexus/internal/ratelimit"
)

// fakeAssetsTMDB 是假 TMDB：详情 + 附加图片清单（images / credits / person images）+ 图片字节。
// 记录收到的请求路径，用于断言「开关关闭时不发附加图片请求」。
type fakeAssetsTMDB struct {
	srv         *httptest.Server
	mu          sync.Mutex
	hits        map[string]int
	logoMissing bool // 让 logo 图片返回 404（模拟图片取不到）
}

func (f *fakeAssetsTMDB) count(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[path]++
}

// hitCount 返回某类请求的次数（前缀匹配）。
func (f *fakeAssetsTMDB) hitCount(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for p, c := range f.hits {
		if strings.Contains(p, prefix) {
			n += c
		}
	}
	return n
}

func newFakeAssetsTMDB(t *testing.T) *fakeAssetsTMDB {
	t.Helper()
	f := &fakeAssetsTMDB{hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/157336", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":157336,"title":"星际穿越","original_title":"Interstellar",
			"release_date":"2014-11-05","overview":"A team travels through a wormhole.",
			"poster_path":"/poster.jpg","backdrop_path":"/fanart.jpg",
			"genres":[{"name":"科幻"}]
		}`))
	})
	mux.HandleFunc("/tv/1399", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":1399,"name":"权力的游戏","first_air_date":"2011-04-17","overview":"NOBEL.",
			"poster_path":"/poster.jpg","backdrop_path":"/fanart.jpg"
		}`))
	})
	mux.HandleFunc("/movie/157336/images", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"logos":[{"file_path":"/logo.png","iso_639_1":null,"width":800,"height":300}],
			"backdrops":[
				{"file_path":"/fanart.jpg"},
				{"file_path":"/bd1.jpg"},
				{"file_path":"/bd2.jpg"},
				{"file_path":"/bd3.jpg"}
			],
			"posters":[{"file_path":"/poster.jpg"}]
		}`))
	})
	mux.HandleFunc("/tv/1399/images", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"logos":[{"file_path":"/logo.png"}],
			"backdrops":[{"file_path":"/fanart.jpg"},{"file_path":"/bd1.jpg"}],
			"posters":[]
		}`))
	})
	mux.HandleFunc("/movie/157336/credits", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cast":[
				{"id":101,"name":"Matthew McConaughey","order":0},
				{"id":102,"name":"安妮·海瑟薇","order":1},
				{"id":103,"name":"没有头像的演员","order":2}
			]
		}`))
	})
	mux.HandleFunc("/tv/1399/credits", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"cast":[{"id":101,"name":"Matthew McConaughey","order":0}]}`))
	})
	mux.HandleFunc("/person/101/images", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"profiles":[{"file_path":"/p1.jpg"}]}`))
	})
	mux.HandleFunc("/person/102/images", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"profiles":[{"file_path":"/p2.jpg"}]}`))
	})
	mux.HandleFunc("/person/103/images", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"profiles":[]}`))
	})
	mux.HandleFunc("/t/p/", func(w http.ResponseWriter, r *http.Request) {
		f.count(r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/logo.png"):
			if f.logoMissing {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte("LOGO-BYTES"))
		case strings.HasSuffix(r.URL.Path, "/bd1.jpg"):
			_, _ = w.Write([]byte("BACKDROP-1"))
		case strings.HasSuffix(r.URL.Path, "/bd2.jpg"):
			_, _ = w.Write([]byte("BACKDROP-2"))
		case strings.HasSuffix(r.URL.Path, "/bd3.jpg"):
			_, _ = w.Write([]byte("BACKDROP-3"))
		case strings.HasSuffix(r.URL.Path, "/p1.jpg"):
			_, _ = w.Write([]byte("PROFILE-1"))
		case strings.HasSuffix(r.URL.Path, "/p2.jpg"):
			_, _ = w.Write([]byte("PROFILE-2"))
		default:
			_, _ = w.Write([]byte("IMG:" + r.URL.Path))
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// newAssetsScraper 构造开启「可选落地项」的刮削器。
func newAssetsScraper(f *fakeAssetsTMDB, a AssetsConfig) *TMDBScraper {
	return NewTMDBScraper(TMDBConfig{
		APIKey:       "key",
		BaseURL:      f.srv.URL,
		ImageBaseURL: f.srv.URL + "/t/p",
		Assets:       a,
	})
}

// allAssets 打开全部可选落地项。
func allAssets() AssetsConfig {
	return AssetsConfig{Enabled: true, Logo: true, Stills: true, PersonHeadshots: true, MaxStills: 3, MaxHeadshots: 3}
}

func TestAssetsLandingFollowsEmbyNaming(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, allAssets())
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if card.Title != "星际穿越" {
		t.Fatalf("标题不对: %+v", card)
	}
	if card.Logo.Name != "clearlogo.png" {
		t.Errorf("logo 文件名不对: %q", card.Logo.Name)
	}
	if len(card.Stills) != 3 {
		t.Fatalf("剧照应有 3 张（主背景 /fanart.jpg 已落 fanart.jpg，跳过），得到 %d: %+v", len(card.Stills), card.Stills)
	}
	for i, want := range []string{"fanart_2.jpg", "fanart_3.jpg", "fanart_4.jpg"} {
		if card.Stills[i].Name != want {
			t.Errorf("第 %d 张剧照文件名 = %q, want %q", i, card.Stills[i].Name, want)
		}
	}
	if len(card.PersonImages) != 2 {
		t.Fatalf("演员头像应有 2 个（第三个没有头像），得到 %d: %+v", len(card.PersonImages), card.PersonImages)
	}
	if card.PersonImages[0].Dir != "person" || card.PersonImages[0].Name != "Matthew McConaughey.jpg" {
		t.Errorf("演员头像路径不对: %+v", card.PersonImages[0])
	}
	if card.PersonImages[1].Name != "安妮·海瑟薇.jpg" {
		t.Errorf("演员头像文件名不对: %q", card.PersonImages[1].Name)
	}

	root := t.TempDir()
	dirRel := "电影/欧美/星际穿越 (2014)"
	res, err := WriteDir(root, dirRel, card, nil)
	if err != nil {
		t.Fatalf("落地失败: %v", err)
	}
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	want := map[string]string{
		"movie.nfo":     "",
		"poster.jpg":    "",
		"fanart.jpg":    "",
		"clearlogo.png": "LOGO-BYTES",
		"fanart_2.jpg":  "BACKDROP-1",
		"fanart_3.jpg":  "BACKDROP-2",
		"fanart_4.jpg":  "BACKDROP-3",
		filepath.Join("person", "Matthew McConaughey.jpg"): "PROFILE-1",
		filepath.Join("person", "安妮·海瑟薇.jpg"):              "PROFILE-2",
	}
	for name, content := range want {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("缺少文件 %s: %v（written=%v）", name, err, res.Written)
			continue
		}
		if content != "" && string(b) != content {
			t.Errorf("%s 内容不对: %q", name, string(b))
		}
	}
	// 附加图片与 nfo/poster/fanart 在同一目录（不另起目录）。
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(dirRel), "person")); err != nil {
		t.Errorf("person 子目录不存在: %v", err)
	}
}

func TestAssetsSeriesLandsInShowRootDir(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, allAssets())
	card, err := s.Fetch(context.Background(), Query{TMDBID: 1399, Kind: "series", Season: 1, Episode: 2, Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	root := t.TempDir()
	showDir := "剧集/欧美/权力的游戏 (2011)"
	seasonDir := showDir + "/Season 01"
	if _, err := Write(root, showDir, seasonDir, card, nil); err != nil {
		t.Fatalf("落地失败: %v", err)
	}
	dir := filepath.Join(root, filepath.FromSlash(showDir))
	for _, name := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "fanart_2.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("剧集根目录缺少 %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "person", "Matthew McConaughey.jpg")); err != nil {
		t.Errorf("剧集根目录缺少演员头像: %v", err)
	}
	// 分集目录只放分集 nfo，不放附加图片。
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(seasonDir)))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "S01E02") {
		t.Errorf("季目录内容不对: %+v", entries)
	}
}

func TestAssetsImageFailureDoesNotBlockNFO(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	f.logoMissing = true
	s := newAssetsScraper(f, allAssets())
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("图片取不到不应让刮削失败: %v", err)
	}
	if card.Logo.valid() {
		t.Errorf("logo 下载失败不应挂到卡片上: %+v", card.Logo)
	}
	root := t.TempDir()
	dirRel := "电影/欧美/星际穿越 (2014)"
	res, err := WriteDir(root, dirRel, card, nil)
	if err != nil {
		t.Fatalf("落地失败: %v", err)
	}
	if len(res.AssetErrors) != 0 {
		t.Errorf("下载失败不是落地失败，不该进 AssetErrors: %v", res.AssetErrors)
	}
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	for _, name := range []string{"movie.nfo", "poster.jpg", "fanart.jpg", "fanart_2.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("缺少文件 %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "clearlogo.png")); !os.IsNotExist(err) {
		t.Errorf("logo 取不到不应留下空文件: %v", err)
	}
}

func TestAssetsIdempotentSecondRunDoesNotRewrite(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, allAssets())
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	root := t.TempDir()
	dirRel := "电影/欧美/星际穿越 (2014)"
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	if _, err := WriteDir(root, dirRel, card, nil); err != nil {
		t.Fatalf("首次落地失败: %v", err)
	}
	logoPath := filepath.Join(dir, "clearlogo.png")
	before, err := os.Stat(logoPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	res2, err := WriteDir(root, dirRel, card, nil)
	if err != nil {
		t.Fatalf("二次落地失败: %v", err)
	}
	for _, w := range res2.Written {
		if w == "clearlogo.png" || strings.HasPrefix(w, "fanart_") || strings.HasPrefix(w, "person/") {
			t.Errorf("内容相同不应重写: %v", res2.Written)
		}
	}
	skipped := map[string]bool{}
	for _, s := range res2.Skipped {
		skipped[s] = true
	}
	for _, want := range []string{"clearlogo.png", "fanart_2.jpg", filepath.Join("person", "Matthew McConaughey.jpg")} {
		if !skipped[want] {
			t.Errorf("第二次应跳过 %s，skipped=%v", want, res2.Skipped)
		}
	}
	after, err := os.Stat(logoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("幂等：clearlogo.png 被重写了（mtime 变了）")
	}
}

func TestAssetsDisabledDoesNotFetchOrLand(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	// 零值 = 全部关闭（默认行为，保持既有部署不变）。
	s := newAssetsScraper(f, AssetsConfig{})
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if n := f.hitCount("/images"); n != 0 {
		t.Errorf("开关关闭时不应请求 images，实际 %d 次", n)
	}
	if n := f.hitCount("/credits"); n != 0 {
		t.Errorf("开关关闭时不应请求 credits，实际 %d 次", n)
	}
	if len(card.Assets()) != 0 {
		t.Errorf("开关关闭时卡片不应带附加图片: %+v", card.Assets())
	}
	root := t.TempDir()
	dirRel := "电影/欧美/星际穿越 (2014)"
	res, err := WriteDir(root, dirRel, card, nil)
	if err != nil {
		t.Fatalf("落地失败: %v", err)
	}
	if len(res.Written) != 3 {
		t.Errorf("开关关闭时只应写 3 个文件，得到 %v", res.Written)
	}
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	for _, name := range []string{"clearlogo.png", "fanart_2.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("开关关闭时不应落地 %s: %v", name, err)
		}
	}
}

func TestAssetsRespectsMaxStillsAndMaxHeadshots(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, AssetsConfig{
		Enabled: true, Logo: true, Stills: true, PersonHeadshots: true, MaxStills: 1, MaxHeadshots: 1,
	})
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if len(card.Stills) != 1 {
		t.Errorf("剧照应受 max_stills 限制，得到 %d 张", len(card.Stills))
	}
	if len(card.PersonImages) != 1 {
		t.Errorf("演员头像应受 max_headshots 限制，得到 %d 个", len(card.PersonImages))
	}
}

func TestAssetsCachedBetweenLanguageFallback(t *testing.T) {
	// 语言回退会连抓 zh / en 两次；附加图片应只取一次（缓存），不重复出网。
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, allAssets())
	if _, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN}); err != nil {
		t.Fatalf("zh Fetch 失败: %v", err)
	}
	if _, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangEnUS}); err != nil {
		t.Fatalf("en Fetch 失败: %v", err)
	}
	if n := f.hitCount("/movie/157336/images"); n != 1 {
		t.Errorf("同一 tmdb_id 的 images 请求应只有 1 次，实际 %d 次", n)
	}
}

// TestAssetsDownloadsGoThroughLimiter 图片下载必须经 internal/ratelimit 的同一节流器，
// 不能绕过（BR-4 §4 限速）：开启节流后整次抓取应被串行拉开间隔。
func TestAssetsDownloadsGoThroughLimiter(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	lim := ratelimit.New(ratelimit.Config{
		MinGap: 40 * time.Millisecond, Jitter: 0,
		BackoffBase: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
	})
	s := NewTMDBScraper(TMDBConfig{
		APIKey: "key", BaseURL: f.srv.URL, ImageBaseURL: f.srv.URL + "/t/p",
		Limiter: lim, Assets: allAssets(),
	})
	start := time.Now()
	if _, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN}); err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	elapsed := time.Since(start)
	// 本次抓取 13 次请求（详情/海报/背景/images/credits/3 个 person/5 张图）→ 至少 12 个间隔。
	if elapsed < 300*time.Millisecond {
		t.Errorf("附加图片下载应经同一节流器串行，实际耗时 %s（应 ≥ 300ms）", elapsed)
	}
}

// TestAssetsWriteFailureDoesNotFailScrape 附加图片写盘失败（如 person/ 被占成文件）
// 只记日志与统计，不影响 nfo / poster / fanart 的落地，刮削仍算成功。
func TestAssetsWriteFailureDoesNotFailScrape(t *testing.T) {
	f := newFakeAssetsTMDB(t)
	s := newAssetsScraper(f, allAssets())
	card, err := s.Fetch(context.Background(), Query{TMDBID: 157336, Kind: "movie", Lang: LangZhCN})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	root := t.TempDir()
	dirRel := "电影/欧美/星际穿越 (2014)"
	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 把 person/ 占成普通文件 → 建目录必失败。
	if err := os.WriteFile(filepath.Join(dir, "person"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := WriteDir(root, dirRel, card, nil)
	if err != nil {
		t.Fatalf("附加图片写盘失败不应让整次落地失败: %v", err)
	}
	if len(res.AssetErrors) == 0 {
		t.Errorf("附加图片写盘失败应记入 AssetErrors")
	}
	for _, name := range []string{"movie.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "fanart_2.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("缺少文件 %s: %v（written=%v）", name, err, res.Written)
		}
	}
}

func TestAssetFileNameHelpers(t *testing.T) {
	if got := StillFileName(1, ".jpg"); got != "fanart_2.jpg" {
		t.Errorf("StillFileName(1) = %q", got)
	}
	if got := StillFileName(3, "jpg"); got != "fanart_4.jpg" {
		t.Errorf("StillFileName(3) = %q", got)
	}
	if got := LogoFileName(".png"); got != "clearlogo.png" {
		t.Errorf("LogoFileName = %q", got)
	}
	if got := LogoFileName(".svg"); got != "clearlogo.svg" {
		t.Errorf("LogoFileName(非 PNG) = %q", got)
	}
	if got := LogoFileName(""); got != "clearlogo.png" {
		t.Errorf("LogoFileName(空) = %q", got)
	}
	if got := PersonFileName("演员/名字", ".jpg"); got != filepath.Join("person", "演员_名字.jpg") {
		t.Errorf("PersonFileName = %q", got)
	}
}
