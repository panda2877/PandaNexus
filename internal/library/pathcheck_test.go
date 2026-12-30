package library

import (
	"os"
	"path/filepath"
	"testing"
)

func writeStrm(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", rel, err)
	}
}

func TestCheckPathsAllAligned(t *testing.T) {
	root := t.TempDir()
	rel1 := "电影/科幻/片名 (2024)/片名 (2024) - 1080p.strm"
	rel2 := "电视剧/国产剧/剧名 (2023)/Season 01/剧名 (2023) - S01E01.strm"
	writeStrm(t, root, rel1, "http://hub.test:8080/play/pc-movie\n")
	writeStrm(t, root, rel2, "http://hub.test:8080/play/pc-series\n")

	links := []StrmLinkRow{
		{Pickcode: "pc-movie", RelPath: rel1, Mode: ModeRedirect},
		{Pickcode: "pc-series", RelPath: rel2, Mode: ModeRedirect},
	}
	issues, checked, err := CheckPaths(root, links, PathCheckOptions{
		MediaRoot:        root,
		EmbyLibraryPaths: []string{filepath.Join(root, "电影"), filepath.Join(root, "电视剧")},
		ExpectRedirect:   true,
	})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	if checked != 2 {
		t.Fatalf("checked = %d, want 2", checked)
	}
	if len(issues) != 0 {
		t.Fatalf("期望 0 失配，得到 %+v", issues)
	}
	mismatchCount, byKind := SummarizePathIssues(checked, issues)
	if mismatchCount != 0 || len(byKind) != 0 {
		t.Fatalf("Summarize = (%d,%v), want (0,{})", mismatchCount, byKind)
	}

	// 库路径为 root 本身也可覆盖电影/电视剧两个子目录。
	issues, _, err = CheckPaths(root, links, PathCheckOptions{
		EmbyLibraryPaths: []string{root},
		ExpectRedirect:   true,
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("库路径=root 应全对齐: issues=%+v err=%v", issues, err)
	}
}

func TestCheckPathsMissingEmptyAndRedirectMismatch(t *testing.T) {
	root := t.TempDir()
	relMissing := "电影/缺失/x.strm"
	relEmpty := "电影/空文件/x.strm"
	relWrong := "电影/错pickcode/x.strm"
	writeStrm(t, root, relEmpty, "")
	writeStrm(t, root, relWrong, "http://hub.test/play/pc-other\n")

	links := []StrmLinkRow{
		{Pickcode: "pc-missing", RelPath: relMissing},
		{Pickcode: "pc-empty", RelPath: relEmpty},
		{Pickcode: "pc-right", RelPath: relWrong},
	}
	issues, checked, err := CheckPaths(root, links, PathCheckOptions{ExpectRedirect: true})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	if checked != 3 {
		t.Fatalf("checked = %d, want 3", checked)
	}
	if len(issues) != 3 {
		t.Fatalf("issues = %+v, want 3", issues)
	}
	wantKinds := []string{PathIssueStrmMissing, PathIssueStrmEmpty, PathIssueRedirectMismatch}
	for i, want := range wantKinds {
		if issues[i].Kind != want {
			t.Errorf("issue[%d].Kind = %q, want %q (detail=%s)", i, issues[i].Kind, want, issues[i].Detail)
		}
		if issues[i].Pickcode != links[i].Pickcode || issues[i].RelPath != links[i].RelPath {
			t.Errorf("issue[%d] 条目信息不符: %+v", i, issues[i])
		}
	}
}

func TestCheckPathsRelPathEscape(t *testing.T) {
	root := t.TempDir()
	links := []StrmLinkRow{
		{Pickcode: "pc1", RelPath: "../evil.strm"},
		{Pickcode: "pc2", RelPath: "/etc/passwd.strm"},
		{Pickcode: "pc3", RelPath: "电影/../../outside.strm"},
		{Pickcode: "pc4", RelPath: ""},
	}
	issues, checked, err := CheckPaths(root, links, PathCheckOptions{})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	if checked != len(links) {
		t.Fatalf("checked = %d, want %d", checked, len(links))
	}
	if len(issues) != len(links) {
		t.Fatalf("issues = %+v, want %d 条 invalid_rel_path", issues, len(links))
	}
	for i, is := range issues {
		if is.Kind != PathIssueInvalidRelPath {
			t.Errorf("issue[%d].Kind = %q, want %q (%s)", i, is.Kind, PathIssueInvalidRelPath, is.Detail)
		}
	}
}

func TestCheckPathsEmbyLibraryPathBoundary(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "media")
	rel := "电影/a.strm"
	writeStrm(t, root, rel, "http://hub/play/pc1\n")
	links := []StrmLinkRow{{Pickcode: "pc1", RelPath: rel}}

	// /media vs /media2：朴素前缀匹配会误认为 /media2 在 /media 下，必须按分隔符边界判失配。
	issues, _, err := CheckPaths(root, links, PathCheckOptions{
		EmbyLibraryPaths: []string{
			filepath.Join(tmp, "media2"),
			filepath.Join(tmp, "media2", "电影"),
			filepath.Join(tmp, "media2", "电视剧"),
		},
	})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	if len(issues) != 1 || issues[0].Kind != PathIssueEmbyLibraryPath {
		t.Fatalf("media/media2 边界失配应记 emby_library_path: %+v", issues)
	}
	if pathWithin(filepath.Join(tmp, "media2"), root) {
		t.Fatalf("pathWithin 不应把 media2 当作 media 的子目录")
	}

	// 缺少「电视剧」库：仅配置 root/电影 时不满足每个 media 子目录都落在库路径内。
	issues, _, err = CheckPaths(root, links, PathCheckOptions{
		EmbyLibraryPaths: []string{filepath.Join(root, "电影")},
	})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	if len(issues) != 1 || issues[0].Kind != PathIssueEmbyLibraryPath {
		t.Fatalf("缺少电视剧子目录应失配: %+v", issues)
	}
}

func TestCheckPathsSummarizeByKindAndRootChecks(t *testing.T) {
	root := t.TempDir()
	rel := "电影/空/x.strm"
	writeStrm(t, root, rel, "")
	links := []StrmLinkRow{
		{Pickcode: "pc1", RelPath: rel},
		{Pickcode: "pc2", RelPath: rel},
		{Pickcode: "pc3", RelPath: rel},
	}
	issues, _, err := CheckPaths(root, links, PathCheckOptions{
		MediaRoot:        filepath.Join(root, "other"),
		EmbyLibraryPaths: []string{filepath.Join(root, "电影")},
	})
	if err != nil {
		t.Fatalf("CheckPaths: %v", err)
	}
	mismatchCount, byKind := SummarizePathIssues(len(links), issues)
	if mismatchCount != len(issues) {
		t.Fatalf("mismatchCount = %d, want %d", mismatchCount, len(issues))
	}
	if byKind[PathIssueMediaRoot] != 3 || byKind[PathIssueEmbyLibraryPath] != 3 || byKind[PathIssueStrmEmpty] != 3 {
		t.Fatalf("byKind = %v, 期望每类各 3", byKind)
	}
	if _, ok := byKind["不存在"]; ok {
		t.Fatalf("byKind 不应含不存在的 key")
	}

	// root 为空：每条记 invalid_root，不读盘。
	emptyIssues, checked, err := CheckPaths("", links, PathCheckOptions{})
	if err != nil {
		t.Fatalf("CheckPaths empty root: %v", err)
	}
	if checked != len(links) || len(emptyIssues) != len(links) {
		t.Fatalf("empty root checked=%d issues=%+v", checked, emptyIssues)
	}
	for _, is := range emptyIssues {
		if is.Kind != PathIssueInvalidRoot {
			t.Errorf("Kind = %q, want %q", is.Kind, PathIssueInvalidRoot)
		}
	}
}
