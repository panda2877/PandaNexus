package metadata

import "testing"

func TestTargetDirs(t *testing.T) {
	cases := []struct {
		name     string
		strmRel  string
		dir      string
		episode  string
	}{
		{
			name:    "电影",
			strmRel: "电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm",
			dir:     "电影/华语电影/扬名立万 (2021)",
			episode: "",
		},
		{
			name:    "剧集",
			strmRel: "剧集/欧美剧/三体 (2023)/Season 01/三体 (2023) - S01E03.strm",
			dir:     "剧集/欧美剧/三体 (2023)",
			episode: "剧集/欧美剧/三体 (2023)/Season 01",
		},
	}
	for _, c := range cases {
		dir, ep := TargetDirs(c.strmRel)
		if dir != c.dir || ep != c.episode {
			t.Errorf("%s: TargetDirs = (%q,%q), want (%q,%q)", c.name, dir, ep, c.dir, c.episode)
		}
	}
}

func TestParseSE(t *testing.T) {
	s, e := ParseSE("剧集/欧美剧/三体 (2023)/Season 01/三体 (2023) - S01E03 - 1080p.strm")
	if s != 1 || e != 3 {
		t.Errorf("ParseSE = (%d,%d), want (1,3)", s, e)
	}
	if s, e := ParseSE("电影/华语电影/扬名立万 (2021)/扬名立万 (2021).strm"); s != 0 || e != 0 {
		t.Errorf("非分集文件应返回 (0,0)，得到 (%d,%d)", s, e)
	}
}
