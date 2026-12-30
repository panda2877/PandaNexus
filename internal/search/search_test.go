package search

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pandanexus/internal/store"
)

func TestParsePastedLink(t *testing.T) {
	hexHash := "0123456789abcdef0123456789abcdef01234567"
	rawHash, _ := hex.DecodeString(hexHash)
	b32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawHash)

	cases := []struct {
		name    string
		input   string
		panType string
		landing string
		code    string
		hash    string
		display bool
		wantURL string
		wantErr bool
	}{
		{
			name:    "115 带提取码文案",
			input:   "【资源】https://115.com/s/sw123abc?password=abcd 提取码：abcd",
			panType: "115", landing: LandingTransfer, code: "abcd", wantURL: "https://115.com/s/sw123abc?password=abcd",
		},
		{
			name:    "夸克 pwd query",
			input:   "https://pan.quark.cn/s/abc123?pwd=xy9z 复制打开",
			panType: "quark", landing: LandingTransfer, code: "xy9z", wantURL: "https://pan.quark.cn/s/abc123?pwd=xy9z",
		},
		{
			name:    "百度仅展示",
			input:   "链接: https://pan.baidu.com/s/1abcDEF?pwd=1234 提取码: 1234",
			panType: "baidu", landing: LandingDisplay, code: "1234", display: true, wantURL: "https://pan.baidu.com/s/1abcDEF?pwd=1234",
		},
		{
			name:    "阿里云盘仅展示",
			input:   "https://www.aliyundrive.com/s/xyz999",
			panType: "other", landing: LandingDisplay, display: true, wantURL: "https://www.aliyundrive.com/s/xyz999",
		},
		{
			name:    "磁力 hex 大写归一",
			input:   "magnet:?xt=urn:btih:" + strings.ToUpper(hexHash) + "&dn=Movie",
			panType: "magnet", landing: LandingOffline, hash: hexHash, wantURL: "magnet:?xt=urn:btih:" + hexHash + "&dn=Movie",
		},
		{
			name:    "磁力 base32 归一 hex",
			input:   "magnet:?xt=urn:btih:" + b32,
			panType: "magnet", landing: LandingOffline, hash: hexHash, wantURL: "magnet:?xt=urn:btih:" + hexHash,
		},
		{
			name:    "115 password query 提取码",
			input:   "https://115.com/s/sw123abc?password=Ab12",
			panType: "115", landing: LandingTransfer, code: "ab12", wantURL: "https://115.com/s/sw123abc?password=Ab12",
		},
		{
			name:    "torrent 链接",
			input:   "https://example.com/download/abc.torrent",
			panType: "torrent", landing: LandingOffline, wantURL: "https://example.com/download/abc.torrent",
		},
		{
			name:    "无法识别",
			input:   "这不是链接",
			wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParsePastedLink(c.input)
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望错误，得到 %+v", got)
				}
				if !errors.Is(err, ErrUnsupportedLink) {
					t.Fatalf("错误未包裹 ErrUnsupportedLink: %v", err)
				}
				if !strings.Contains(err.Error(), "支持") {
					t.Fatalf("错误文案应说明支持形态: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.PanType != c.panType || got.Landing != c.landing {
				t.Fatalf("pan/landing = %s/%s, want %s/%s", got.PanType, got.Landing, c.panType, c.landing)
			}
			if got.DisplayOnly != c.display {
				t.Fatalf("DisplayOnly = %v, want %v", got.DisplayOnly, c.display)
			}
			if c.display && got.Note == "" {
				t.Fatalf("仅展示形态应带 Note")
			}
			if got.ExtractCode != c.code {
				t.Fatalf("ExtractCode = %q, want %q", got.ExtractCode, c.code)
			}
			if got.InfoHash != c.hash {
				t.Fatalf("InfoHash = %q, want %q", got.InfoHash, c.hash)
			}
			if got.URL != c.wantURL {
				t.Fatalf("URL = %q, want %q", got.URL, c.wantURL)
			}
		})
	}
}

func TestBuildSourcesRSSAdapters(t *testing.T) {
	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	dmhyRSS := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>dmhy</title>
<item>
  <title>[字幕组] 测试动画 第01话 [1080p][简繁日内嵌]</title>
  <link>https://share.dmhy.org/topics/view/123.html</link>
  <description><![CDATA[大小：350.5MB 提取码：ab12 <a href="magnet:?xt=urn:btih:` + hash + `">magnet</a>]]></description>
  <pubDate>Mon, 01 Jan 2024 00:00:00 +0800</pubDate>
  <enclosure url="magnet:?xt=urn:btih:` + hash + `" type="application/x-bittorrent" length="367000000"/>
</item>
<item>
  <title>无链接条目 1080p</title>
  <link>https://share.dmhy.org/topics/view/456.html</link>
</item>
</channel></rss>`

	mikanRSS := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>mikan</title>
<item>
  <title>测试番 [4K]</title>
  <link>https://mikanani.me/Home/Episode/abc</link>
  <enclosure url="/Download/2024/test.torrent" type="application/x-bittorrent"/>
</item>
</channel></rss>`

	nyaaRSS := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:nyaa="https://nyaa.si/xmlns/nyaa"><channel><title>nyaa</title>
<item>
  <title>Test Anime 2160p</title>
  <link>https://nyaa.si/download/100.torrent</link>
  <nyaa:infoHash>` + hash + `</nyaa:infoHash>
  <nyaa:size>1.5 GiB</nyaa:size>
  <pubDate>Tue, 02 Jan 2024 00:00:00 +0000</pubDate>
</item>
</channel></rss>`

	atomFeed := `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>acgrip</title>
  <entry>
    <title>Atom 动画 [720p]</title>
    <link rel="alternate" href="https://acg.rip/t/123"/>
    <link rel="enclosure" type="application/x-bittorrent" href="https://acg.rip/t/123.torrent"/>
    <published>2024-01-03T00:00:00Z</published>
  </entry>
</feed>`

	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.RequestURI())
		switch {
		case strings.HasPrefix(r.URL.Path, "/dmhy"):
			w.Header().Set("Content-Type", "application/rss+xml")
			io.WriteString(w, dmhyRSS)
		case strings.HasPrefix(r.URL.Path, "/mikan"):
			io.WriteString(w, mikanRSS)
		case strings.HasPrefix(r.URL.Path, "/nyaa"):
			io.WriteString(w, nyaaRSS)
		case strings.HasPrefix(r.URL.Path, "/acg"):
			io.WriteString(w, atomFeed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	specs := []SourceSpec{
		{Name: "dmhy", Kind: "dmhy", URL: srv.URL + "/dmhy/rss.xml", Enabled: true},
		{Name: "mikan", Kind: "mikan", URL: srv.URL + "/mikan/RSS/Search", Enabled: true},
		{Name: "nyaa", Kind: "nyaa", URL: srv.URL + "/nyaa/?page=rss", Enabled: true},
		{Name: "acgrip", Kind: "acgrip", URL: srv.URL + "/acg/rss.xml", Enabled: true},
		{Name: "unknown", Kind: "not-exist", URL: srv.URL + "/x", Enabled: true},
	}
	sources := BuildSources(specs, srv.Client())
	if len(sources) != 4 {
		t.Fatalf("BuildSources len = %d, want 4", len(sources))
	}
	byName := map[string]Source{}
	for _, s := range sources {
		byName[s.Meta().Name] = s
	}

	ctx := context.Background()
	// dmhy
	items, err := byName["dmhy"].Fetch(ctx, "测试")
	if err != nil {
		t.Fatalf("dmhy fetch: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("dmhy items = %d, want 2", len(items))
	}
	norm, invalid := NormalizeWithStats("dmhy", items)
	if len(norm) != 1 || invalid != 1 {
		t.Fatalf("dmhy valid=%d invalid=%d, want 1/1", len(norm), invalid)
	}
	if norm[0].PanType != "magnet" || norm[0].InfoHash != hash || norm[0].Quality != "1080p" {
		t.Fatalf("dmhy normalized = %+v", norm[0])
	}
	if norm[0].Size != "350.5MB" && norm[0].Size != "350.00 MiB" {
		t.Fatalf("dmhy size = %q", norm[0].Size)
	}
	if norm[0].ExtractCode != "ab12" {
		t.Fatalf("dmhy extract code = %q", norm[0].ExtractCode)
	}
	if uri, _ := gotPath.Load().(string); !strings.Contains(uri, "keyword=") {
		t.Fatalf("dmhy request should carry keyword param, got %q", uri)
	}

	// mikan：相对 .torrent 链接解析为绝对，不伪造磁力
	items, err = byName["mikan"].Fetch(ctx, "测试番")
	if err != nil {
		t.Fatalf("mikan fetch: %v", err)
	}
	norm, invalid = NormalizeWithStats("mikan", items)
	if len(norm) != 1 || invalid != 0 {
		t.Fatalf("mikan valid=%d invalid=%d", len(norm), invalid)
	}
	if norm[0].PanType != "torrent" || norm[0].ShareURL != srv.URL+"/Download/2024/test.torrent" {
		t.Fatalf("mikan normalized = %+v", norm[0])
	}
	if norm[0].Quality != "4K" {
		t.Fatalf("mikan quality = %q", norm[0].Quality)
	}

	// nyaa
	items, err = byName["nyaa"].Fetch(ctx, "Test")
	if err != nil {
		t.Fatalf("nyaa fetch: %v", err)
	}
	norm, _ = NormalizeWithStats("nyaa", items)
	if len(norm) != 1 || norm[0].InfoHash != hash || norm[0].Size != "1.5 GiB" {
		t.Fatalf("nyaa normalized = %+v", norm)
	}

	// acgrip atom
	items, err = byName["acgrip"].Fetch(ctx, "Atom")
	if err != nil {
		t.Fatalf("acgrip fetch: %v", err)
	}
	norm, _ = NormalizeWithStats("acgrip", items)
	if len(norm) != 1 || norm[0].PanType != "torrent" || norm[0].ShareURL != "https://acg.rip/t/123.torrent" {
		t.Fatalf("acgrip normalized = %+v", norm)
	}
}

func TestRSSTimeoutAndHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/notrss":
			io.WriteString(w, "<html><body>blocked</body></html>")
		default:
			time.Sleep(200 * time.Millisecond)
			io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	}))
	defer srv.Close()

	specs := []SourceSpec{
		{Name: "bad500", Kind: "rss", URL: srv.URL + "/500", Options: map[string]string{"mode": "full"}, Enabled: true},
		{Name: "notrss", Kind: "rss", URL: srv.URL + "/notrss", Options: map[string]string{"mode": "full"}, Enabled: true},
	}
	sources := BuildSources(specs, srv.Client())
	ctx := context.Background()
	if _, err := sources[0].Fetch(ctx, "x"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("HTTP 500 should fail, err=%v", err)
	}
	if _, err := sources[1].Fetch(ctx, "x"); err == nil {
		t.Fatalf("non-RSS body should fail parse")
	}

	slow := BuildSources([]SourceSpec{{Name: "slow", Kind: "rss", URL: srv.URL + "/slow", Enabled: true}}, srv.Client())[0]
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := slow.Fetch(ctx2, "x"); err == nil {
		t.Fatalf("slow source should fail under timeout context")
	}
}

func TestTGChannelSource(t *testing.T) {
	html := `<html><body>
<div class="tgme_widget_message_wrap">
 <div class="tgme_widget_message_text">资源：测试电影 1080p 提取码：cd34 <a href="https://115.com/s/swabc">115</a> <a href="magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb">magnet</a></div>
 <time datetime="2024-01-05T10:00:00+00:00"></time>
</div>
<div class="tgme_widget_message_text">没有链接的消息 <a href="https://example.com/page">page</a></div>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/s/testchan" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, html)
	}))
	defer srv.Close()

	specs := []SourceSpec{{Name: "tg", Kind: "tg-channel", URL: srv.URL + "/s/testchan", Enabled: true}}
	srcs := BuildSources(specs, srv.Client())
	if len(srcs) != 1 || srcs[0].Meta().Kind != "tg-channel" {
		t.Fatalf("tg source build failed: %+v", srcs)
	}
	items, err := srcs[0].Fetch(context.Background(), "测试")
	if err != nil {
		t.Fatalf("tg fetch: %v", err)
	}
	norm, invalid := NormalizeWithStats("tg", items)
	if len(norm) != 2 {
		t.Fatalf("tg valid = %d (%+v), want 2", len(norm), norm)
	}
	_ = invalid
	seen := map[string]Item{}
	for _, it := range norm {
		seen[it.PanType] = it
	}
	if seen["115"].ExtractCode != "cd34" || seen["115"].Quality != "1080p" {
		t.Fatalf("tg 115 item = %+v", seen["115"])
	}
	if seen["magnet"].InfoHash == "" {
		t.Fatalf("tg magnet missing infohash: %+v", seen["magnet"])
	}
}

func TestTGChannelPreviewDisabled(t *testing.T) {
	// 频道未开放 t.me/s 预览：302 跳到频道落地页，页面无消息内容。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/quanku123", http.StatusFound)
	}))
	defer srv.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/s/testchan" {
			http.Redirect(w, r, "/quanku123", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><head><title>Telegram: Contact @quanku123</title></head><body>If you have Telegram, you can view and join.</body></html>`)
	}))
	defer srv2.Close()

	specs := []SourceSpec{{Name: "tg-no-preview", Kind: "tg-channel", URL: srv2.URL + "/s/testchan", Enabled: true}}
	src := BuildSources(specs, srv.Client())[0]
	_, err := src.Fetch(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "未开放网页预览") {
		t.Fatalf("preview-disabled channel should fail with explicit error, err=%v", err)
	}
}

type fakeSource struct {
	meta    SourceMeta
	fail    atomic.Bool
	empty   atomic.Bool
	sleep   time.Duration
	calls   atomic.Int32
	items   []Item
	lastCtx atomic.Value
}

func (f *fakeSource) Meta() SourceMeta { return f.meta }

func (f *fakeSource) Fetch(ctx context.Context, keyword string) ([]Item, error) {
	f.calls.Add(1)
	if f.sleep > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.sleep):
		}
	}
	if f.fail.Load() {
		return nil, errors.New("upstream broke")
	}
	if f.empty.Load() {
		return []Item{}, nil
	}
	out := make([]Item, len(f.items))
	copy(out, f.items)
	return out, nil
}

func newTestAggregator(t *testing.T, srcs []Source, cfg Config) (*Aggregator, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("st.Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return New(st, srcs, cfg), st
}

func TestSourceHealthStateMachineAndCheckSource(t *testing.T) {
	hash := "cccccccccccccccccccccccccccccccccccccccc"
	src := &fakeSource{meta: SourceMeta{Name: "flaky", Kind: "rss", Enabled: true, Priority: 10}}
	src.fail.Store(true)
	a, st := newTestAggregator(t, []Source{src}, Config{})

	// 第 1 次失败：degraded，fail_count=1
	out, err := a.CheckSource(context.Background(), "flaky")
	if err != nil {
		t.Fatalf("CheckSource: %v", err)
	}
	if out.Status != "failed" || out.Health != SourceHealthDegraded || out.FailCount != 1 {
		t.Fatalf("1st fail outcome = %+v", out)
	}
	// 第 2 次：仍 degraded，fail_count=2
	out, _ = a.CheckSource(context.Background(), "flaky")
	if out.Health != SourceHealthDegraded || out.FailCount != 2 {
		t.Fatalf("2nd fail outcome = %+v", out)
	}
	// 第 3 次：failed，fail_count=3
	out, _ = a.CheckSource(context.Background(), "flaky")
	if out.Health != SourceHealthFailed || out.FailCount != 3 {
		t.Fatalf("3rd fail outcome = %+v", out)
	}
	row, err := st.GetSource(context.Background(), "flaky")
	if err != nil {
		t.Fatalf("GetSource: %v", err)
	}
	if row.Status != "failed" || row.FailCount != 3 {
		t.Fatalf("stored source = %+v", row)
	}
	// 不自动停用、不自动删除
	if !row.Enabled {
		t.Fatalf("source should not be auto-disabled")
	}
	if list, _ := st.ListSources(context.Background()); len(list) != 1 {
		t.Fatalf("source should not be auto-deleted: %+v", list)
	}

	// 成功一次恢复 ok 且清零
	src.fail.Store(false)
	src.items = []Item{{Title: "电影 1080p", ShareURL: "https://115.com/s/sw1?password=abcd", PanType: "115"}}
	out, _ = a.CheckSource(context.Background(), "flaky")
	if out.Status != "ok" || out.Health != SourceHealthOK || out.FailCount != 0 {
		t.Fatalf("recover outcome = %+v", out)
	}
	row, _ = st.GetSource(context.Background(), "flaky")
	if row.Status != "ok" || row.FailCount != 0 || row.LastOKAt == "" {
		t.Fatalf("stored recovered source = %+v", row)
	}
	_ = hash
}

func TestEmptyStreakHintAndNoHealthChange(t *testing.T) {
	src := &fakeSource{meta: SourceMeta{Name: "empty", Kind: "rss", Enabled: true}}
	src.empty.Store(true)
	a, st := newTestAggregator(t, []Source{src}, Config{})

	for i := 1; i <= 3; i++ {
		out, err := a.CheckSource(context.Background(), "empty")
		if err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
		if out.Status != "ok" || out.Health != SourceHealthOK {
			t.Fatalf("empty result should stay ok, outcome=%+v", out)
		}
		if out.EmptyStreak != i {
			t.Fatalf("empty streak = %d, want %d", out.EmptyStreak, i)
		}
		if i < 3 && out.Hint != "" {
			t.Fatalf("hint too early at %d: %+v", i, out)
		}
		if i == 3 && out.Hint != "empty_streak" {
			t.Fatalf("expected empty_streak hint at 3, got %+v", out)
		}
	}
	row, _ := st.GetSource(context.Background(), "empty")
	if row.Status != "ok" || row.EmptyStreak != 3 || row.Hint != "empty_streak" {
		t.Fatalf("stored source = %+v", row)
	}
}

func TestSearchQueryGroupingStatsHistoryAndInLibrary(t *testing.T) {
	hash := "dddddddddddddddddddddddddddddddddddddddd"
	okSrc := &fakeSource{
		meta: SourceMeta{Name: "oksrc", Kind: "rss", Enabled: true, Priority: 20},
		items: []Item{
			{Title: "星际穿越 2014 4K", ShareURL: "https://pan.quark.cn/s/abc?pwd=abcd", PanType: "quark"},
			{Title: "磁力资源 1080p", InfoHash: hash}, // 无 URL 但有 infohash → 归一并补磁力
			{Title: "无效条目"}, // 无链接 → 计入无效
		},
	}
	badSrc := &fakeSource{meta: SourceMeta{Name: "badsrc", Kind: "rss", Enabled: true, Priority: 10}}
	badSrc.fail.Store(true)
	skipSrc := &fakeSource{meta: SourceMeta{Name: "skipsrc", Kind: "rss", Enabled: false, Priority: 30}}
	skipSrc.items = []Item{{Title: "不应出现", ShareURL: "https://115.com/s/sw999"}}

	a, st := newTestAggregator(t, []Source{okSrc, badSrc, skipSrc}, Config{
		InLibraryDetail: func(it Item) (string, string, bool) {
			if strings.Contains(it.Title, "星际穿越") {
				return "title", "按片名匹配", true
			}
			return "", "", false
		},
	})
	ctx := context.Background()

	resp, err := a.SearchQuery(ctx, Query{Keyword: "星际 穿越", Type: "movie", Year: "2014"})
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if resp.Type != "movie" || resp.Year != "2014" {
		t.Fatalf("Type/Year should pass through: %+v", resp)
	}
	if len(resp.Sources) != 3 {
		t.Fatalf("sources = %d, want 3 (grouped)", len(resp.Sources))
	}
	// priority 排序：skipsrc(30) > oksrc(20) > badsrc(10)
	if resp.Sources[0].Source != "skipsrc" || resp.Sources[0].Status != "skipped" || resp.Sources[0].Health != SourceHealthDisabled {
		t.Fatalf("disabled source outcome = %+v", resp.Sources[0])
	}
	if resp.Sources[0].Items == nil || len(resp.Sources[0].Items) != 0 {
		t.Fatalf("disabled source must not fetch items: %+v", resp.Sources[0])
	}
	var okOut, badOut SourceOutcome
	for _, so := range resp.Sources {
		switch so.Source {
		case "oksrc":
			okOut = so
		case "badsrc":
			badOut = so
		}
	}
	if okOut.Status != "ok" || len(okOut.Items) != 2 || okOut.InvalidCount != 1 {
		t.Fatalf("oksrc outcome = %+v", okOut)
	}
	if badOut.Status != "failed" || badOut.Health != SourceHealthDegraded || badOut.FailCount != 1 {
		t.Fatalf("badsrc outcome = %+v", badOut)
	}
	if resp.TotalValid != 2 || resp.InvalidCount != 1 {
		t.Fatalf("totals valid=%d invalid=%d", resp.TotalValid, resp.InvalidCount)
	}
	// 已在库：title 级来自回调
	for _, it := range okOut.Items {
		if strings.Contains(it.Title, "星际穿越") {
			if !it.InLibrary || it.InLibraryLevel != "title" || it.InLibraryNote == "" {
				t.Fatalf("in-library title marking failed: %+v", it)
			}
		} else if it.PanType == "magnet" {
			if it.InfoHash != hash || !strings.HasPrefix(it.ShareURL, "magnet:?xt=urn:btih:"+hash) {
				t.Fatalf("magnet normalization failed: %+v", it)
			}
		}
	}
	if okSrc.calls.Load() != 1 {
		t.Fatalf("oksrc calls = %d", okSrc.calls.Load())
	}

	// 每次调用都写新历史，不覆盖旧记录；Type/Year 落库
	resp2, err := a.SearchQuery(ctx, Query{Keyword: "星际 穿越", Type: "movie", Year: "2014"})
	if err != nil {
		t.Fatalf("second SearchQuery: %v", err)
	}
	if resp2.RequestID == 0 || resp2.RequestID == resp.RequestID {
		t.Fatalf("each search must create new history: id1=%d id2=%d", resp.RequestID, resp2.RequestID)
	}
	if !resp2.Cached {
		t.Fatalf("second identical search should hit cache")
	}
	if okSrc.calls.Load() != 1 {
		t.Fatalf("cached search should not refetch, calls=%d", okSrc.calls.Load())
	}
	reqs, err := st.ListSearchRequests(ctx, 10)
	if err != nil || len(reqs) != 2 {
		t.Fatalf("history count = %d err=%v", len(reqs), err)
	}
	if reqs[0].Type != "movie" || reqs[0].Year != "2014" || !strings.Contains(reqs[0].DetailJSON, "fail_count") {
		t.Fatalf("history request = %+v", reqs[0])
	}
	rows, err := st.ListSearchResults(ctx, resp.RequestID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("history results = %d err=%v", len(rows), err)
	}
	foundInLib := false
	for _, r := range rows {
		if r.InLibrary && r.InLibraryLevel == "title" {
			foundInLib = true
		}
		if r.ShareURL == "" {
			t.Fatalf("result persisted fields wrong: %+v", r)
		}
		if r.PanType == "magnet" && r.InfoHash == "" {
			t.Fatalf("magnet result should persist infohash: %+v", r)
		}
	}
	if !foundInLib {
		t.Fatalf("in-library level should be persisted: %+v", rows)
	}
}

func TestSetSourceEnabledRuntime(t *testing.T) {
	src := &fakeSource{
		meta:  SourceMeta{Name: "toggled", Kind: "rss", Enabled: true, Priority: 1},
		items: []Item{{Title: "测试 1080p", ShareURL: "https://115.com/s/sw1"}},
	}
	a, st := newTestAggregator(t, []Source{src}, Config{})
	ctx := context.Background()

	if err := a.SetSourceEnabled(ctx, "toggled", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	row, _ := st.GetSource(ctx, "toggled")
	if row.Enabled {
		t.Fatalf("source should be disabled in store")
	}
	list, _ := a.Sources(ctx)
	if len(list) != 1 || list[0].Enabled || list[0].Status != "disabled" {
		t.Fatalf("Sources() disabled view = %+v", list)
	}
	resp, err := a.SearchQuery(ctx, Query{Keyword: "测试"})
	if err != nil {
		t.Fatalf("SearchQuery disabled: %v", err)
	}
	if len(resp.Sources) != 1 || resp.Sources[0].Status != "skipped" {
		t.Fatalf("disabled outcome = %+v", resp.Sources)
	}
	if src.calls.Load() != 0 {
		t.Fatalf("disabled source must not be fetched, calls=%d", src.calls.Load())
	}

	if err := a.SetSourceEnabled(ctx, "toggled", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	row, _ = st.GetSource(ctx, "toggled")
	if !row.Enabled {
		t.Fatalf("source should be enabled in store")
	}
	resp, err = a.SearchQuery(ctx, Query{Keyword: "测试"})
	if err != nil {
		t.Fatalf("SearchQuery enabled: %v", err)
	}
	if resp.TotalValid != 1 || src.calls.Load() != 1 {
		t.Fatalf("enabled source should fetch: resp=%+v calls=%d", resp, src.calls.Load())
	}
	if err := a.SetSourceEnabled(ctx, "nope", true); err == nil {
		t.Fatalf("unknown source should error")
	}
}

func TestSearchQueryTimeoutCountsFailure(t *testing.T) {
	slow := &fakeSource{meta: SourceMeta{Name: "slow", Kind: "rss", Enabled: true}, sleep: 200 * time.Millisecond}
	a, _ := newTestAggregator(t, []Source{slow}, Config{PerSourceTimeout: 40 * time.Millisecond})
	start := time.Now()
	resp, err := a.SearchQuery(context.Background(), Query{Keyword: "x"})
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if time.Since(start) > 180*time.Millisecond {
		t.Fatalf("timeout should cut off quickly, took %v", time.Since(start))
	}
	so := resp.Sources[0]
	if so.Status != "timeout" || so.Health != SourceHealthDegraded || so.FailCount != 1 {
		t.Fatalf("timeout outcome = %+v", so)
	}
}

func TestNormalizeDropsInvalidAndDedupes(t *testing.T) {
	hash := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	items := []Item{
		{Title: "a", ShareURL: "https://pan.quark.cn/s/abc?pwd=ab12"},
		{Title: "a dup", ShareURL: "https://pan.quark.cn/s/abc?pwd=ab12"},
		{Title: "magnet 1", ShareURL: "magnet:?xt=urn:btih:" + strings.ToUpper(hash)},
		{Title: "magnet dup", ShareURL: "magnet:?xt=urn:btih:" + hash + "&dn=x"},
		{Title: "invalid no link"},
		{Title: "invalid webpage", ShareURL: "https://example.com/article/1"},
	}
	out, invalid := NormalizeWithStats("s", items)
	if len(out) != 2 || invalid != 2 {
		t.Fatalf("valid=%d invalid=%d out=%+v", len(out), invalid, out)
	}
	if out[0].PanType != "quark" || out[0].IsQuark != true && out[0].PanType == "quark" {
		// IsQuark 不在归一化中强制，但 PanType 必须识别
		if out[0].PanType != "quark" {
			t.Fatalf("quark pan type = %+v", out[0])
		}
	}
	if out[1].PanType != "magnet" || out[1].InfoHash != hash || out[1].Landing != LandingOffline {
		t.Fatalf("magnet normalized = %+v", out[1])
	}
	if out[0].ExtractCode != "ab12" || out[0].Quality != "未知" {
		t.Fatalf("quark extras = %+v", out[0])
	}
}
