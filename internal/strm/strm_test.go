package strm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testURL = "https://cdn.example.invalid/video/abc?t=123&sign=deadbeef"

func TestMovieRelPath(t *testing.T) {
	got, err := MovieRelPath("科幻", "星际穿越", 2014, 157336, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	want := "电影/科幻/星际穿越 (2014) {tmdbid=157336}/星际穿越 (2014) - 1080p.strm"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	got, err = MovieRelPath("", "无副标题: 测试", 2014, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	want = "电影/无副标题_ 测试 (2014)/无副标题_ 测试 (2014).strm"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSeriesEpisodeRelPath(t *testing.T) {
	got, err := SeriesEpisodeRelPath("国产剧", "漫长的季节", 2023, 1, 2, 12345, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "电视剧/国产剧/漫长的季节 (2023) {tmdbid=12345}/Season 01/漫长的季节 (2023) - S01E02.strm"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	got, err = SeriesEpisodeRelPath("", "剧", 2023, 1, 1, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	want = "电视剧/剧 (2023)/Season 01/剧 (2023) - S01E01.strm"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if _, err := SeriesEpisodeRelPath("", "剧", 2023, 0, 1, 0, ""); err == nil {
		t.Fatal("season=0 应报错")
	}
}

func TestRender(t *testing.T) {
	out, err := Render(testURL)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != testURL+"\n" {
		t.Fatalf("内容不符: %q", out)
	}
	for _, bad := range []string{
		"",
		"   ",
		testURL + "\r\n" + testURL,
		testURL + " extra",
		"file:///tmp/x.mkv",
		"#EXTINF:-1,title",
		"https://x.invalid/a?cookie=UID=1",
	} {
		if _, err := Render(bad); err == nil {
			t.Fatalf("应拒绝 %q", bad)
		}
	}
}

func TestWriteAtomicIdempotentAndOverwrite(t *testing.T) {
	root := t.TempDir()
	rel := "电影/科幻/片名 (2024)/片名 (2024) - 1080p.strm"

	changed, err := WriteAtomic(root, rel, testURL)
	if err != nil || !changed {
		t.Fatalf("首次写入 changed=%v err=%v", changed, err)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testURL+"\n" {
		t.Fatalf("文件内容不符: %q", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Join(root, filepath.FromSlash(rel))), ".片名 (2024) - 1080p.strm.tmp")); !os.IsNotExist(err) {
		t.Fatalf("不应残留临时文件 (err=%v)", err)
	}

	changed, err = WriteAtomic(root, rel, testURL)
	if err != nil || changed {
		t.Fatalf("相同 URL 应 skipped，changed=%v err=%v", changed, err)
	}

	changed, err = WriteAtomic(root, rel, testURL+"&v=2")
	if err != nil || !changed {
		t.Fatalf("URL 变化应覆盖，changed=%v err=%v", changed, err)
	}
}

func TestWriteAtomicRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"../evil.strm", "/etc/x.strm2", "a/b.txt", ""} {
		if _, err := WriteAtomic(root, rel, testURL); err == nil {
			t.Fatalf("应拒绝 relPath=%q", rel)
		}
	}
}

func TestURLHash(t *testing.T) {
	if URLHash(testURL) != URLHash(" "+testURL+" ") {
		t.Fatal("hash 应先 trim")
	}
	if URLHash(testURL) == URLHash(testURL+"&v=2") {
		t.Fatal("不同 URL 的 hash 应不同")
	}
}

func TestClassifyFailure(t *testing.T) {
	cases := map[int]string{
		401: FailureLinkInvalid,
		403: FailureLinkInvalid,
		404: FailureResourceDeleted,
		410: FailureResourceDeleted,
		500: FailureUnknown,
		0:   FailureUnknown,
	}
	for code, want := range cases {
		if got := ClassifyFailure(code, ""); got != want {
			t.Fatalf("status=%d got=%q want=%q", code, got, want)
		}
	}
}

func TestRenderNoCRLF(t *testing.T) {
	out, _ := Render(testURL)
	if strings.Contains(string(out), "\r") {
		t.Fatal("不得包含 CR")
	}
}
