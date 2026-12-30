// Package library：BR-12 路径失配检查（BR-A11 / BR-12.2）。
//
// 本文件提供纯函数 CheckPaths 与可复用扫描器 ScanPaths：
//   - CheckPaths 只接收 strm_link / media_item 的行切片与检查参数，不访问网络/Emby；
//   - 每条规则不满足记一条 PathIssue，Kind 使用本文件导出的常量；
//   - 路径前缀比较按路径分隔符边界进行（避免 /media 误匹配 /media2）。
package library

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"pandanexus/internal/store"
)

// PathIssue Kind 取值。
const (
	PathIssueInvalidRoot      = "invalid_root"      // root 为空
	PathIssueMediaRoot        = "media_root"        // 与配置/目标 MediaRoot 不一致
	PathIssueInvalidRelPath   = "invalid_rel_path"  // rel 为空、绝对路径、含 .. 或越界
	PathIssueStrmMissing      = "strm_missing"      // .strm 不存在或不是普通文件
	PathIssueStrmUnreadable   = "strm_unreadable"   // .strm 读取失败
	PathIssueStrmEmpty        = "strm_empty"        // .strm 为空（或仅空白）
	PathIssueRedirectMismatch = "redirect_mismatch" // ExpectRedirect 时内容不是 /play/<pickcode>
	PathIssueEmbyLibraryPath  = "emby_library_path" // Emby 库路径与 media root / 子目录失配
)

// PathIssue 是一条路径失配记录。
type PathIssue struct {
	Kind     string
	Pickcode string
	RelPath  string
	Detail   string
}

// PathCheckOptions 是路径失配检查参数。
type PathCheckOptions struct {
	// MediaRoot 是配置/迁移目标声明的媒体库根目录；非空时与 root 规范化比较，不一致记 media_root。
	MediaRoot string
	// EmbyLibraryPaths 是 Emby 中媒体库配置的路径列表（如 /media、/media/电影、/media/电视剧）。
	// 非空时要求：至少一条库路径是 root 或 root 的子目录；且「电影」「电视剧」两个媒体子目录
	// （与 embyclient.DefaultLibrarySpecs 口径一致）都落在某条库路径内。
	EmbyLibraryPaths []string
	// ExpectRedirect 为 true 时要求 .strm 内容为中枢 302 换链地址：/play/<pickcode>
	// （与 library.Service 渲染的 <PlayBaseURL>/<url.PathEscape(pickcode)> 一致）。
	ExpectRedirect bool
}

// StrmLinkRow 是路径检查所需的最小行（strm_link + media_item.strm_rel_path）。
// 与 store.Link / store.MediaItem 解耦，便于离线构造与复用。
type StrmLinkRow struct {
	Pickcode string
	RelPath  string
	Mode     string // redirect | direct（仅透传，不参与路径失配判定）
	URL      string
}

// mediaSubdirs 是 BR-5/BR-3 约定的媒体子目录（对应 embyclient.DefaultLibrarySpecs 的 电影/电视剧）。
var mediaSubdirs = []string{"电影", "电视剧"}

// CheckPaths 对 links 逐条执行路径失配检查：
//
//	a. root 非空；rel 非空、非绝对路径、不含 ..，且 Join(root, rel) 不越出 root；
//	b. root/rel 的 .strm 文件存在且非空；
//	c. ExpectRedirect 时 .strm 首行须为 .../play/<pickcode>（含转义形式）；
//	d. EmbyLibraryPaths 非空时库路径与 root / 媒体子目录口径一致，否则记 emby_library_path。
//
// 每条不满足的规则追加一条 PathIssue；checked 为处理过的 links 条数。
func CheckPaths(root string, links []StrmLinkRow, opts PathCheckOptions) (mismatches []PathIssue, checked int, err error) {
	checked = len(links)
	cleanRoot := strings.TrimSpace(root)
	if cleanRoot == "" {
		for _, l := range links {
			mismatches = append(mismatches, PathIssue{
				Kind: PathIssueInvalidRoot, Pickcode: l.Pickcode, RelPath: l.RelPath,
				Detail: "媒体库根目录为空",
			})
		}
		return mismatches, checked, nil
	}
	cleanRoot = filepath.Clean(cleanRoot)

	// 若同时给了 opts.MediaRoot，先校验它是否与实际 root 一致。
	mediaRootMismatch := ""
	if cfgRoot := strings.TrimSpace(opts.MediaRoot); cfgRoot != "" {
		absRoot, aerr := filepath.Abs(cleanRoot)
		absCfg, cerr := filepath.Abs(filepath.Clean(cfgRoot))
		if aerr != nil || cerr != nil || absRoot != absCfg {
			mediaRootMismatch = fmt.Sprintf("实际 root=%q 与 MediaRoot=%q 不一致", cleanRoot, cfgRoot)
		}
	}

	// Emby 库路径口径对 root 生效（与单条 rel 无关），先算一次错误说明。
	libErrText := ""
	if len(opts.EmbyLibraryPaths) > 0 {
		if lerr := checkEmbyLibraryPaths(cleanRoot, opts.EmbyLibraryPaths); lerr != nil {
			libErrText = lerr.Error()
		}
	}

	for _, l := range links {
		issueBase := PathIssue{Pickcode: l.Pickcode, RelPath: l.RelPath}
		if mediaRootMismatch != "" {
			pi := issueBase
			pi.Kind = PathIssueMediaRoot
			pi.Detail = mediaRootMismatch
			mismatches = append(mismatches, pi)
		}
		if libErrText != "" {
			pi := issueBase
			pi.Kind = PathIssueEmbyLibraryPath
			pi.Detail = libErrText
			mismatches = append(mismatches, pi)
		}

		full, relIssue := resolveWithinRoot(cleanRoot, l.RelPath)
		if relIssue != "" {
			pi := issueBase
			pi.Kind = PathIssueInvalidRelPath
			pi.Detail = relIssue
			mismatches = append(mismatches, pi)
			continue
		}

		info, statErr := os.Stat(full)
		if statErr != nil {
			pi := issueBase
			pi.Kind = PathIssueStrmMissing
			pi.Detail = fmt.Sprintf("stat %s: %v", full, statErr)
			mismatches = append(mismatches, pi)
			continue
		}
		if !info.Mode().IsRegular() {
			pi := issueBase
			pi.Kind = PathIssueStrmMissing
			pi.Detail = fmt.Sprintf("%s 不是普通文件", full)
			mismatches = append(mismatches, pi)
			continue
		}
		data, readErr := os.ReadFile(full)
		if readErr != nil {
			pi := issueBase
			pi.Kind = PathIssueStrmUnreadable
			pi.Detail = fmt.Sprintf("read %s: %v", full, readErr)
			mismatches = append(mismatches, pi)
			continue
		}
		content := strings.TrimSpace(string(data))
		if info.Size() == 0 || content == "" {
			pi := issueBase
			pi.Kind = PathIssueStrmEmpty
			pi.Detail = fmt.Sprintf("%s 为空文件", full)
			mismatches = append(mismatches, pi)
			continue
		}

		if opts.ExpectRedirect {
			if detail := redirectMismatch(content, l.Pickcode); detail != "" {
				pi := issueBase
				pi.Kind = PathIssueRedirectMismatch
				pi.Detail = detail
				mismatches = append(mismatches, pi)
			}
		}
	}
	return mismatches, checked, nil
}

// ScanPaths 是可复用扫描器：用现有 store 方法读 strm_link + media_item，拼成行后调用 CheckPaths。
// 不新增 store 方法、不访问 Emby/网络；上层 CLI/巡检可直接复用。
func ScanPaths(ctx context.Context, root string, st *store.Store, opts PathCheckOptions) ([]PathIssue, int, error) {
	if st == nil {
		return nil, 0, errors.New("library: store 不能为空")
	}
	links, err := st.ListStrmLinks(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("library: 读取 strm_link 失败: %w", err)
	}
	rows := make([]StrmLinkRow, 0, len(links))
	for _, l := range links {
		m, merr := st.GetMediaItem(ctx, l.MediaItemID)
		if merr != nil {
			return nil, 0, fmt.Errorf("library: 读取 media_item %d 失败: %w", l.MediaItemID, merr)
		}
		pc := l.Pickcode
		if pc == "" {
			pc = m.P115Pickcode
		}
		rows = append(rows, StrmLinkRow{
			Pickcode: pc,
			RelPath:  m.StrmRelPath,
			Mode:     l.Mode,
			URL:      l.URL,
		})
	}
	return CheckPaths(root, rows, opts)
}

// SummarizePathIssues 汇总失配结果：mismatchCount = issues 条数，byKind 按 Kind 计数。
// total 为扫描条目总数（供调用方计算对齐条目数 total - mismatchCount）；issues 为空时 byKind 非 nil。
func SummarizePathIssues(total int, issues []PathIssue) (mismatchCount int, byKind map[string]int) {
	_ = total
	byKind = make(map[string]int)
	for _, is := range issues {
		byKind[is.Kind]++
	}
	return len(issues), byKind
}

// resolveWithinRoot 校验 rel 并返回 root/rel 的完整路径；不满足时返回非空错误说明。
func resolveWithinRoot(root, rel string) (string, string) {
	if strings.TrimSpace(rel) == "" {
		return "", "rel 路径为空"
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", fmt.Sprintf("rel 路径必须是相对路径: %q", rel)
	}
	// 同时按 / 与 \ 检查 .. 段（防御跨平台迁移遗留的 Windows 分隔符）。
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Sprintf("rel 路径不得包含 ..: %q", rel)
		}
	}
	fromSlash := filepath.FromSlash(rel)
	if filepath.Clean(fromSlash) == "." {
		return "", fmt.Sprintf("rel 路径非法: %q", rel)
	}
	full := filepath.Join(root, fromSlash)
	relToRoot, err := filepath.Rel(root, full)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", fmt.Sprintf("rel 路径越出媒体库根目录: %q", rel)
	}
	return full, ""
}

// redirectMismatch 校验 .strm 内容首行是否为 .../play/<pickcode>；满足返回空串。
func redirectMismatch(content, pickcode string) string {
	line := content
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "redirect 地址为空行"
	}
	const marker = "/play/"
	idx := strings.Index(line, marker)
	if idx < 0 {
		return fmt.Sprintf("内容缺少 %s 起播地址形式: %q", marker, line)
	}
	rest := line[idx+len(marker):]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	rest = strings.TrimRight(rest, "/")
	if strings.TrimSpace(pickcode) == "" {
		return "条目缺少 pickcode，无法确认 redirect 地址"
	}
	if rest != pickcode && rest != url.PathEscape(pickcode) {
		return fmt.Sprintf("redirect pickcode 不符: 内容=%q 期望 pickcode=%q", rest, pickcode)
	}
	return ""
}

// checkEmbyLibraryPaths 校验 Emby 库路径与 root / 媒体子目录的关系。
func checkEmbyLibraryPaths(root string, libs []string) error {
	root = filepath.Clean(root)
	cleanLibs := make([]string, 0, len(libs))
	for _, lib := range libs {
		lib = strings.TrimSpace(lib)
		if lib == "" {
			continue
		}
		cleanLibs = append(cleanLibs, filepath.Clean(lib))
	}
	if len(cleanLibs) == 0 {
		return fmt.Errorf("EmbyLibraryPaths 均为空")
	}

	// 至少一条库路径是 root 本身或 root 的子目录（按分隔符边界判断）。
	underRoot := false
	for _, lib := range cleanLibs {
		if pathWithin(lib, root) {
			underRoot = true
			break
		}
	}
	if !underRoot {
		return fmt.Errorf("没有任何 Emby 库路径是媒体根 %q 或其子目录（库路径=%v）", root, cleanLibs)
	}

	// 每个 media 子目录都须落在某条库路径内。
	for _, sub := range mediaSubdirs {
		mediaDir := filepath.Join(root, sub)
		covered := false
		for _, lib := range cleanLibs {
			if pathWithin(mediaDir, lib) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("媒体子目录 %q 未落在任何 Emby 库路径内（库路径=%v）", mediaDir, cleanLibs)
		}
	}
	return nil
}

// pathWithin 判断 child 是否等于 parent 或位于 parent 之下（按路径分隔符边界）。
func pathWithin(child, parent string) bool {
	child = filepath.Clean(child)
	parent = filepath.Clean(parent)
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
