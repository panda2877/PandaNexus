package search

import (
	"context"
	"testing"
)

func TestResourceMatchKey(t *testing.T) {
	cases := []struct {
		name string
		item Item
		want string
	}{
		{
			name: "115 同分享码大小写 URL 变体",
			item: Item{Title: "A", ShareURL: "https://115.com/s/swABC?password=1234", PanType: "115"},
			want: "pan:115:swABC",
		},
		{
			name: "夸克带 pwd 同分享码",
			item: Item{Title: "B", ShareURL: "https://pan.quark.cn/s/abc123?pwd=xy9z", PanType: "quark"},
			want: "pan:quark:abc123",
		},
		{
			name: "百度同分享码",
			item: Item{Title: "C", ShareURL: "https://pan.baidu.com/s/1abcDEF?pwd=1234", PanType: "baidu"},
			want: "pan:baidu:1abcDEF",
		},
		{
			name: "磁力 infohash 小写归一",
			item: Item{Title: "D", ShareURL: "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01", PanType: "magnet"},
			want: "ih:abcdef0123456789abcdef0123456789abcdef01",
		},
		{
			name: "种子 infohash 小写归一",
			item: Item{Title: "E", ShareURL: "https://example.com/a.torrent", PanType: "torrent", InfoHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01"},
			want: "ih:abcdef0123456789abcdef0123456789abcdef01",
		},
		{
			name: "无 infohash 种子退化为归一标题",
			item: Item{Title: "星际穿越 2014 4K", ShareURL: "https://example.com/a.torrent", PanType: "torrent"},
			want: "title:星际穿越20144k",
		},
		{
			name: "其他网盘按 provider + 分享码",
			item: Item{Title: "F", ShareURL: "https://www.aliyundrive.com/s/xyz999", PanType: "other"},
			want: "pan:other:阿里云盘:xyz999",
		},
	}
	for _, tc := range cases {
		if got := resourceMatchKey(tc.item); got != tc.want {
			t.Errorf("%s: key=%q want=%q", tc.name, got, tc.want)
		}
	}

	// 标题归一：空白/符号/大小写不影响，年份保留。
	a := Item{Title: "星际穿越.2014.4K", ShareURL: "https://example.com/x.torrent", PanType: "torrent"}
	b := Item{Title: "星际穿越 2014 4K", ShareURL: "https://example.com/y.torrent", PanType: "torrent"}
	if resourceMatchKey(a) != resourceMatchKey(b) {
		t.Errorf("normalized title mismatch: %q vs %q", resourceMatchKey(a), resourceMatchKey(b))
	}
	c := Item{Title: "星际穿越 2015 4K", ShareURL: "https://example.com/z.torrent", PanType: "torrent"}
	if resourceMatchKey(a) == resourceMatchKey(c) {
		t.Errorf("year must be kept: %q", resourceMatchKey(a))
	}
}

func TestSearchQueryAlsoInSourcesHints(t *testing.T) {
	hash := "0123456789abcdef0123456789abcdef01234567"
	srcA := &fakeSource{
		meta: SourceMeta{Name: "srcA", Kind: "rss", Enabled: true, Priority: 30},
		items: []Item{
			{Title: "星战 4K", ShareURL: "https://115.com/s/SAME115", PanType: "115"},
			{Title: "磁力片", InfoHash: hash},
			{Title: "唯一资源 2014", ShareURL: "https://115.com/s/ONLYA", PanType: "115"},
			{Title: "无码种子 2020", ShareURL: "https://example.com/a.torrent", PanType: "torrent"},
			{Title: "不同片.2020", ShareURL: "https://pan.quark.cn/s/diffcode", PanType: "quark"},
		},
	}
	srcB := &fakeSource{
		meta: SourceMeta{Name: "srcB", Kind: "rss", Enabled: true, Priority: 20},
		items: []Item{
			{Title: "星战 4K 另一条", ShareURL: "https://115.com/s/SAME115?password=abcd", PanType: "115"},
			{Title: "磁力片 别名", ShareURL: "magnet:?xt=urn:btih:" + "0123456789ABCDEF0123456789ABCDEF01234567", PanType: "magnet"},
			{Title: "无码种子.2020", ShareURL: "https://example.com/b.torrent", PanType: "torrent"},
			{Title: "不同片.2020", ShareURL: "https://pan.quark.cn/s/othercode", PanType: "quark"},
		},
	}
	srcC := &fakeSource{
		meta: SourceMeta{Name: "srcC", Kind: "rss", Enabled: true, Priority: 10},
		items: []Item{
			{Title: "星战 4K 第三条", ShareURL: "https://115.com/s/SAME115#frag", PanType: "115"},
		},
	}

	a, _ := newTestAggregator(t, []Source{srcA, srcB, srcC}, Config{})
	resp, err := a.SearchQuery(context.Background(), Query{Keyword: "星战"})
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}

	// 分组结构不变：3 个来源各自独立，不合并条目。
	if len(resp.Sources) != 3 {
		t.Fatalf("sources=%d want 3", len(resp.Sources))
	}
	if resp.Sources[0].Source != "srcA" || resp.Sources[1].Source != "srcB" || resp.Sources[2].Source != "srcC" {
		t.Fatalf("source order changed: %+v", []string{resp.Sources[0].Source, resp.Sources[1].Source, resp.Sources[2].Source})
	}
	if len(resp.Sources[0].Items) != 5 || len(resp.Sources[1].Items) != 4 || len(resp.Sources[2].Items) != 1 {
		t.Fatalf("item counts changed: %d %d %d", len(resp.Sources[0].Items), len(resp.Sources[1].Items), len(resp.Sources[2].Items))
	}

	bySource := map[string]SourceOutcome{}
	for _, so := range resp.Sources {
		bySource[so.Source] = so
	}

	// 同分享码跨 3 源：按分组顺序列出其他来源，去重。
	gotA0 := bySource["srcA"].Items[0].AlsoInSources
	if len(gotA0) != 2 || gotA0[0] != "srcB" || gotA0[1] != "srcC" {
		t.Errorf("srcA[0] also=%v want [srcB srcC]", gotA0)
	}
	gotC0 := bySource["srcC"].Items[0].AlsoInSources
	if len(gotC0) != 2 || gotC0[0] != "srcA" || gotC0[1] != "srcB" {
		t.Errorf("srcC[0] also=%v want [srcA srcB]", gotC0)
	}

	// 同 infohash（hex 大小写/url 归一）。
	gotA1 := bySource["srcA"].Items[1].AlsoInSources
	if len(gotA1) != 1 || gotA1[0] != "srcB" {
		t.Errorf("srcA[1] also=%v want [srcB]", gotA1)
	}
	gotB1 := bySource["srcB"].Items[1].AlsoInSources
	if len(gotB1) != 1 || gotB1[0] != "srcA" {
		t.Errorf("srcB[1] also=%v want [srcA]", gotB1)
	}

	// 无分享码 / 无 infohash：退化为归一标题匹配。
	gotA3 := bySource["srcA"].Items[3].AlsoInSources
	if len(gotA3) != 1 || gotA3[0] != "srcB" {
		t.Errorf("srcA[3] title fallback also=%v want [srcB]", gotA3)
	}

	// 不同资源不误判。
	if len(bySource["srcA"].Items[2].AlsoInSources) != 0 {
		t.Errorf("unique resource must have no hint: %v", bySource["srcA"].Items[2].AlsoInSources)
	}
	if len(bySource["srcA"].Items[4].AlsoInSources) != 0 {
		t.Errorf("different share codes must not match: %v", bySource["srcA"].Items[4].AlsoInSources)
	}
}
