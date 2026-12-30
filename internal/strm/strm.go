// Package strm 实现 BR-5 的 .strm 文件落地：命名路径规范、内容渲染、原子写入、失效分类。
//
// 方案依据：docs/tech/br-05-library-playback.md
//   - §2.1 内容格式：纯 URL 单行，LF 结尾，UTF-8 无 BOM，不写 #EXTINF / header / 凭据
//   - §2.2 路径与命名：电影 电影/<分类>/片名 (年份) {tmdbid=xxx}/片名 (年份) - 1080p.strm
//     电视剧 电视剧/<分类>/剧名 (年份) {tmdbid=xxx}/Season 01/剧名 (年份) - S01E01.strm
//   - §7.2 幂等：url_hash 相同不重写；临时文件 + fsync + 原子 rename
package strm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// 失效类型（BR-5 §4.1）
const (
	FailureLinkInvalid     = "link_invalid"     // 直链失效（过期/签名/鉴权失败）
	FailureResourceDeleted = "resource_deleted" // 资源被删除
	FailureUnknown         = "unknown"          // 网络/5xx 等，不算失效
)

const (
	kindMovie  = "电影"
	kindSeries = "电视剧"
)

var unsafeChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

// sanitize 清洗进入路径的标题：替换文件系统非法字符、压缩空白、去掉首尾空白与尾部点。
func sanitize(s string) string {
	s = strings.TrimSpace(s)
	s = unsafeChars.ReplaceAllString(s, "_")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, ". ")
	return s
}

// titleWithYear 生成 "片名 (年份)"；年份缺失时只用片名。
func titleWithYear(title string, year int) (string, error) {
	t := sanitize(title)
	if t == "" {
		return "", errors.New("strm: 标题为空，无法生成路径")
	}
	if year > 0 {
		return fmt.Sprintf("%s (%d)", t, year), nil
	}
	return t, nil
}

// dirWithTMDB 生成目录名：片名 (年份) {tmdbid=xxx}；tmdbID<=0 时不加后缀。
func dirWithTMDB(title string, year int, tmdbID int) (string, error) {
	base, err := titleWithYear(title, year)
	if err != nil {
		return "", err
	}
	if tmdbID > 0 {
		base += fmt.Sprintf(" {tmdbid=%d}", tmdbID)
	}
	return base, nil
}

// MovieRelPath 返回电影条目相对媒体库根目录的 .strm 路径（BR-5 §2.2）。
// 目录名带 {tmdbid=xxx} 后缀（tmdbID<=0 不加），文件名不带；quality 为空时不写质量段。
func MovieRelPath(category, title string, year, tmdbID int, quality string) (string, error) {
	dir, err := dirWithTMDB(title, year, tmdbID)
	if err != nil {
		return "", err
	}
	name, err := titleWithYear(title, year)
	if err != nil {
		return "", err
	}
	if q := sanitize(quality); q != "" {
		name += " - " + q
	}
	return path.Join(kindMovie, sanitize(category), dir, name+".strm"), nil
}

// SeriesEpisodeRelPath 返回电视剧分集条目相对媒体库根目录的 .strm 路径（BR-5 §2.2）。
// 剧集根目录带 {tmdbid=xxx} 后缀（tmdbID<=0 不加），分集文件名不带。
func SeriesEpisodeRelPath(category, title string, year, season, episode, tmdbID int, quality string) (string, error) {
	dir, err := dirWithTMDB(title, year, tmdbID)
	if err != nil {
		return "", err
	}
	base, err := titleWithYear(title, year)
	if err != nil {
		return "", err
	}
	if season < 1 || episode < 1 {
		return "", fmt.Errorf("strm: 季/集号非法 season=%d episode=%d", season, episode)
	}
	name := fmt.Sprintf("%s - S%02dE%02d", base, season, episode)
	if q := sanitize(quality); q != "" {
		name += " - " + q
	}
	return path.Join(kindSeries, sanitize(category), dir, fmt.Sprintf("Season %02d", season), name+".strm"), nil
}

// Render 渲染 .strm 文件内容：纯 URL 单行 + LF。
// 拒绝空值、多行、空白、非 http(s)、以及疑似 header/凭据的写法（BR-5 §2.1）。
func Render(rawURL string) ([]byte, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return nil, errors.New("strm: URL 为空")
	}
	if strings.ContainsAny(u, "\r\n") {
		return nil, errors.New("strm: URL 不得包含换行")
	}
	if strings.ContainsAny(u, " \t") {
		return nil, errors.New("strm: URL 不得包含空白字符")
	}
	lower := strings.ToLower(u)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return nil, errors.New("strm: 内容必须是 http(s) URL")
	}
	for _, bad := range []string{"cookie", "authorization", "header", "#extinf"} {
		if strings.Contains(lower, bad) {
			return nil, fmt.Errorf("strm: URL 中不得出现 %q（凭据/header 不允许写入 .strm）", bad)
		}
	}
	return []byte(u + "\n"), nil
}

// URLHash 返回归一化后 URL 的 sha256 十六进制摘要，用于幂等比对与脱敏记录。
func URLHash(rawURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawURL)))
	return hex.EncodeToString(sum[:])
}

// safeRelPath 校验相对路径不越出媒体库根目录。
func safeRelPath(rel string) (string, error) {
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
	clean := path.Clean(rel)
	if clean == "." || clean == "" || strings.HasPrefix(clean, "../") || clean == ".." {
		return "", fmt.Errorf("strm: 非法相对路径 %q", rel)
	}
	return clean, nil
}

// WriteAtomic 在 root/relPath 原子写入 .strm。
// 返回 changed=false 表示文件已存在且内容相同（幂等 skipped）。临时文件写失败不产生半截文件。
func WriteAtomic(root, relPath, rawURL string) (changed bool, err error) {
	content, err := Render(rawURL)
	if err != nil {
		return false, err
	}
	rel, err := safeRelPath(relPath)
	if err != nil {
		return false, err
	}
	if !strings.HasSuffix(strings.ToLower(rel), ".strm") {
		return false, fmt.Errorf("strm: 目标路径必须以 .strm 结尾: %q", rel)
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if old, err := os.ReadFile(full); err == nil && string(old) == string(content) {
		return false, nil
	}
	tmp := filepath.Join(dir, "."+filepath.Base(full)+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, full); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return true, nil
}

// ClassifyFailure 把 115 响应映射到失效类型（BR-5 §4.1）。
// 注意：具体状态码/body 特征待 M-6 实测回填，此前按通用 HTTP 语义占位。
func ClassifyFailure(status int, body string) string {
	switch status {
	case 401, 403:
		return FailureLinkInvalid
	case 404, 410:
		return FailureResourceDeleted
	case 0:
		return FailureUnknown
	}
	return FailureUnknown
}
