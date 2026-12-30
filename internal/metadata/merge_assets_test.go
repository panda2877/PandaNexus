package metadata

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestMergeCardMergesAssets 语言回退时附加图片（BR-4.7）也要参与补全。
//
// 真机可能出现的形态：zh-CN 分支的详情拿到了，但附加图片清单/演职员表那两次请求
// 失败（限流、超时），于是 primary 没有 logo/剧照/头像；en-US 分支取到了。
// 若 mergeCard 只补标量字段，这批图会被丢掉 —— 等于白取一遍。
func TestMergeCardMergesAssets(t *testing.T) {
	zh := Card{TMDBID: 1, Kind: "movie", Title: "中文标题", Year: 2020}
	en := Card{
		TMDBID: 1, Kind: "movie", Title: "English Title", Year: 2020,
		Overview: "EN overview", Genres: []string{"Sci-Fi"},
		Logo:         Asset{Name: "clearlogo.png", Data: []byte("logo")},
		Stills:       []Asset{{Name: "fanart_2.jpg", Data: []byte("still")}},
		PersonImages: []Asset{{Dir: "person", Name: "演员甲.jpg", Data: []byte("face")}},
	}
	out := mergeCard(zh, en)
	if !out.Logo.valid() {
		t.Error("回退应补上 logo")
	}
	if len(out.Stills) != 1 {
		t.Errorf("回退应补上剧照，得到 %d 张", len(out.Stills))
	}
	if len(out.PersonImages) != 1 {
		t.Errorf("回退应补上演员头像，得到 %d 张", len(out.PersonImages))
	}
	// 标题等已有字段仍以中文为准。
	if out.Title != "中文标题" {
		t.Errorf("已有标题不应被覆盖，得到 %q", out.Title)
	}
}

// TestMergeCardKeepsPrimaryAssets 主分支已有附加图片时不被回退覆盖（优先中文）。
func TestMergeCardKeepsPrimaryAssets(t *testing.T) {
	zh := Card{
		TMDBID: 1, Kind: "movie", Title: "中文标题",
		Logo:   Asset{Name: "clearlogo.png", Data: []byte("zh-logo")},
		Stills: []Asset{{Name: "fanart_2.jpg", Data: []byte("zh-still")}},
	}
	en := Card{
		TMDBID: 1, Title: "English Title", Overview: "EN overview",
		Logo:   Asset{Name: "clearlogo.png", Data: []byte("en-logo")},
		Stills: []Asset{{Name: "fanart_2.jpg", Data: []byte("en-still")}},
	}
	out := mergeCard(zh, en)
	if string(out.Logo.Data) != "zh-logo" {
		t.Errorf("logo 应以主分支为准，得到 %q", string(out.Logo.Data))
	}
	if len(out.Stills) != 1 || string(out.Stills[0].Data) != "zh-still" {
		t.Errorf("剧照应以主分支为准，得到 %+v", out.Stills)
	}
}

// TestScrapeFallbackLandsAssetsFromFallbackLang 端到端：zh 无图、en 有图 ⇒ 图照样落地。
func TestScrapeFallbackLandsAssetsFromFallbackLang(t *testing.T) {
	ctx := context.Background()
	st, root, itemID := newScrapeEnv(t)
	zh := Card{TMDBID: 9001, Kind: "movie", Title: "回退取图", Year: 2021} // 缺简介 → 触发回退
	en := Card{
		TMDBID: 9001, Kind: "movie", Title: "Fallback Assets", Year: 2021,
		Overview: "EN overview", Genres: []string{"剧情"},
		Logo:         Asset{Name: "clearlogo.png", Data: []byte("logo-bytes")},
		Stills:       []Asset{{Name: "fanart_2.jpg", Data: []byte("still-bytes")}},
		PersonImages: []Asset{{Dir: "person", Name: "演员甲.jpg", Data: []byte("face-bytes")}},
	}
	fs := &FakeScraper{Cards: map[int64]Card{9001: zh}, ENCards: map[int64]Card{9001: en}}
	svc := NewService(st, fs, Config{Root: root})

	res, err := svc.Scrape(ctx, Request{MediaItemID: itemID, TMDBID: 9001, Kind: "movie", DirRel: "电影/未分类/回退取图 (2021)"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDone {
		t.Fatalf("res = %+v", res)
	}
	dir := filepath.Join(root, "电影/未分类/回退取图 (2021)")
	for _, name := range []string{
		LogoFileName("png"),
		StillFileName(1, "jpg"),
		PersonFileName("演员甲", "jpg"),
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Errorf("回退语言取到的附加图片应落地：%s (%v)", name, err)
		}
	}
}
