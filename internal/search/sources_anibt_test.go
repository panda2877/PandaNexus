package search

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// 夹具按 2026-12-28 实测 https://anibt.net/rss/magnets.xml 的真实结构裁剪：
// RSS 2.0 + anibt 命名空间扩展 + 嵌套 <torrent xmlns="https://anibt.moe/xmlns/0.1/">（含 infohash）。
const anibtFixture = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:anibt="https://anibt.net/xmlns/rss/1.0/">
  <channel>
    <title>AniBT Anime Releases - Search: Frieren</title>
    <link>https://anibt.net/magnets</link>
    <description>Latest anime releases</description>
    <item>
      <title>[7³ACG] 葬送的芙莉莲/Sousou no Frieren S01 | 01-28+SPx11 [简繁字幕] BDrip 1080p x265 OPUS 2.0</title>
      <link>https://anibt.net/release/rel_U6lR5dHzDTZS</link>
      <guid isPermaLink="false">rel_U6lR5dHzDTZS</guid>
      <pubDate>Fri, 28 Aug 2026 23:15:47 +0800</pubDate>
      <anibt:type>anime</anibt:type>
      <anibt:releaseId>rel_U6lR5dHzDTZS</anibt:releaseId>
      <anibt:releasePageUrl>https://anibt.net/release/rel_U6lR5dHzDTZS</anibt:releasePageUrl>
      <anibt:torrentUrl>https://anibt.net/api/torrent/rel_U6lR5dHzDTZS.torrent</anibt:torrentUrl>
      <anibt:animeTitle>葬送的芙莉莲</anibt:animeTitle>
      <anibt:animeTitleEnglish>Frieren: Beyond the Journey&apos;s End</anibt:animeTitleEnglish>
      <anibt:fileSize>52023960599</anibt:fileSize>
      <description><![CDATA[<p><strong>葬送的芙莉莲 / Frieren: Beyond the Journey's End</strong></p>
<p>SIZE : 48.451 GiB</p>
<p><a href="https://anibt.net/api/torrent/rel_U6lR5dHzDTZS.torrent">下载种子</a></p>]]></description>
      <torrent xmlns="https://anibt.moe/xmlns/0.1/">
        <link>https://anibt.net/release/rel_U6lR5dHzDTZS</link>
        <contentLength>52023960599</contentLength>
        <pubDate>2026-08-28T23:15:47+08:00</pubDate>
        <infohash>82b85cfd2c634cbef831e939e6fcb11cdfa73faf</infohash>
        <filename>[7³ACG] 葬送的芙莉莲/Sousou no Frieren S01</filename>
      </torrent>
      <enclosure url="https://anibt.net/api/torrent/rel_U6lR5dHzDTZS.torrent" length="52023960599" type="application/x-bittorrent" />
    </item>
    <item>
      <title>[喵萌奶茶屋&amp;LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 38 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]</title>
      <link>https://anibt.net/release/rel_Byb79mFg8aaI</link>
      <guid isPermaLink="false">rel_Byb79mFg8aaI</guid>
      <pubDate>Sat, 19 Dec 2026 22:31:05 +0800</pubDate>
      <anibt:type>anime</anibt:type>
      <anibt:releaseId>rel_Byb79mFg8aaI</anibt:releaseId>
      <anibt:fileSize>785740972</anibt:fileSize>
      <description><![CDATA[<p>⬇️ <a href="https://anibt.net/release/rel_Byb79mFg8aaI">查看详情</a></p>]]></description>
      <torrent xmlns="https://anibt.moe/xmlns/0.1/">
        <link>https://anibt.net/release/rel_Byb79mFg8aaI</link>
        <contentLength>785740972</contentLength>
        <pubDate>2026-12-19T22:31:05+08:00</pubDate>
        <infohash>aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</infohash>
      </torrent>
    </item>
    <item>
      <title>仅详情页无种子/磁力 1080p</title>
      <link>https://anibt.net/release/rel_NoTarget</link>
      <pubDate>Sat, 19 Dec 2026 22:00:00 +0800</pubDate>
      <anibt:fileSize>1024</anibt:fileSize>
    </item>
  </channel>
</rss>`

func TestAniBTAdapterDefaultConfig(t *testing.T) {
	sources := BuildSources([]SourceSpec{{Name: "anibt", Kind: "anibt", Enabled: true}}, nil)
	if len(sources) != 1 {
		t.Fatalf("BuildSources len = %d, want 1", len(sources))
	}
	rs, ok := sources[0].(*rssSource)
	if !ok {
		t.Fatalf("anibt source type = %T, want *rssSource", sources[0])
	}
	if rs.baseURL != "https://anibt.net/rss/magnets.xml" {
		t.Fatalf("anibt default URL = %q, want https://anibt.net/rss/magnets.xml", rs.baseURL)
	}
	if rs.keywordParam != "q" {
		t.Fatalf("anibt keywordParam = %q, want q", rs.keywordParam)
	}
	if !rs.preferTorrent {
		t.Fatalf("anibt should prefer torrent/magnet candidate links")
	}
}

func TestAniBTAdapterFetchAndParse(t *testing.T) {
	var gotPath atomic.Value
	var gotQuery atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		gotQuery.Store(r.URL.RawQuery)
		if r.URL.Path != "/rss/magnets.xml" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		io.WriteString(w, anibtFixture)
	}))
	defer srv.Close()

	specs := []SourceSpec{{Name: "anibt", Kind: "anibt", URL: srv.URL + "/rss/magnets.xml", Enabled: true}}
	sources := BuildSources(specs, srv.Client())
	ctx := context.Background()
	items, err := sources[0].Fetch(ctx, "Frieren")
	if err != nil {
		t.Fatalf("anibt fetch: %v", err)
	}
	if path, _ := gotPath.Load().(string); path != "/rss/magnets.xml" {
		t.Fatalf("request path = %q, want /rss/magnets.xml", path)
	}
	if q, _ := gotQuery.Load().(string); !strings.Contains(q, "q=Frieren") {
		t.Fatalf("anibt request should carry q= keyword param, got %q", q)
	}

	norm, invalid := NormalizeWithStats("anibt", items)
	if len(norm) != 2 || invalid != 1 {
		t.Fatalf("anibt valid=%d invalid=%d, want 2/1", len(norm), invalid)
	}

	// 条目 1：enclosure .torrent + 嵌套 <torrent><infohash> + anibt:fileSize（字节）
	first := norm[0]
	if first.PanType != "torrent" || first.Landing != LandingOffline {
		t.Fatalf("first pan/landing = %s/%s", first.PanType, first.Landing)
	}
	if first.ShareURL != "https://anibt.net/api/torrent/rel_U6lR5dHzDTZS.torrent" {
		t.Fatalf("first ShareURL = %q", first.ShareURL)
	}
	if first.InfoHash != "82b85cfd2c634cbef831e939e6fcb11cdfa73faf" {
		t.Fatalf("first InfoHash = %q", first.InfoHash)
	}
	if first.Size != "48.45 GiB" {
		t.Fatalf("first Size = %q, want 48.45 GiB", first.Size)
	}
	if first.PublishedAt != "Fri, 28 Aug 2026 23:15:47 +0800" {
		t.Fatalf("first PublishedAt = %q", first.PublishedAt)
	}
	if first.Quality != "1080p" {
		t.Fatalf("first Quality = %q", first.Quality)
	}
	if !strings.Contains(first.Title, "葬送的芙莉莲") || !strings.Contains(first.Title, "Sousou no Frieren") {
		t.Fatalf("first Title = %q", first.Title)
	}

	// 条目 2：无 enclosure，仅嵌套 <torrent><infohash> → 回退生成磁力
	second := norm[1]
	if second.PanType != "magnet" || second.Landing != LandingOffline {
		t.Fatalf("second pan/landing = %s/%s", second.PanType, second.Landing)
	}
	if second.ShareURL != "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("second ShareURL = %q", second.ShareURL)
	}
	if second.InfoHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("second InfoHash = %q", second.InfoHash)
	}
	if second.Size != "749.34 MiB" {
		t.Fatalf("second Size = %q, want 749.34 MiB", second.Size)
	}
}
