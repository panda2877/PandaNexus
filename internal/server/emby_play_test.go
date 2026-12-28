package server

import "testing"

func TestEmbyStreamItemID(t *testing.T) {
	cases := []struct {
		path string
		id   string
		ok   bool
	}{
		{"/Videos/7/stream", "7", true},
		{"/videos/7/original.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/videos/7/stream.mkv", "7", true},
		{"/videos/7/originality", "7", true},
		{"/Videos/7/stream.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/Items/12/Download", "12", true},
		{"/Audio/3/stream", "3", true},
		{"/Videos/7/stream", "7", true},
		{"/videos/7/original.mkv", "7", true},
		{"/Videos/7/original", "7", true},
		{"/videos/7/stream.mkv", "7", true},
		{"/videos/7/originality", "7", true},
		{"/Items/7", "", false},
		{"/Videos/7/Images/Backdrop", "", false},
		{"/System/Info", "", false},
		{"/", "", false},
	}
	for _, c := range cases {
		got, ok := embyStreamItemID(c.path)
		if ok != c.ok || got != c.id {
			t.Errorf("embyStreamItemID(%q) = (%q,%v)，期望 (%q,%v)", c.path, got, ok, c.id, c.ok)
		}
	}
}

func TestStrmRelFromEmbyPath(t *testing.T) {
	s := &Server{}
	s.cfg.Emby.MediaMount = "/media"
	cases := []struct {
		path string
		rel  string
		ok   bool
	}{
		{"/media/电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm", "电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm", true},
		{"/media/_drill/a.strm", "_drill/a.strm", true},
		{"/media/电影/扬名立万.mkv", "", false}, // 非 .strm 不拦
		{"/other/a.strm", "", false},      // 前缀不是 media_mount
		{"", "", false},
	}
	for _, c := range cases {
		rel, ok := s.strmRelFromEmbyPath(c.path)
		if ok != c.ok || rel != c.rel {
			t.Errorf("strmRelFromEmbyPath(%q) = (%q,%v)，期望 (%q,%v)", c.path, rel, ok, c.rel, c.ok)
		}
	}
}

func TestStrmRelFromEmbyPathDefaultMount(t *testing.T) {
	// 未配 media_mount 时回退 "/media"。
	s := &Server{}
	rel, ok := s.strmRelFromEmbyPath("/media/x.strm")
	if !ok || rel != "x.strm" {
		t.Fatalf("默认 mount 应解析成功，得到 (%q,%v)", rel, ok)
	}
}
