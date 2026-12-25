package metadata

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ErrEmptyCard 表示卡片没有标题等核心字段——宁可失败也绝不写空元数据（BR-4 §5）。
var ErrEmptyCard = errors.New("metadata: 卡片标题为空，拒绝写入空元数据")

// WriteResult 是一次落地结果。
type WriteResult struct {
	Written []string // 本次实际写入（内容有变化）的文件
	Skipped []string // 内容相同、跳过的文件
}

// FilesFor 返回默认落地文件清单（BR-4 §3 落地清单）。
// 电影：movie.nfo、poster.jpg、fanart.jpg
// 剧集：tvshow.nfo、poster.jpg、fanart.jpg、seasonNN-poster.jpg、每集 SxxEyy.nfo
func FilesFor(kind string, season int) []string {
	if kind == "series" || kind == "tv" {
		if season < 1 {
			season = 1
		}
		return []string{
			"tvshow.nfo", "poster.jpg", "fanart.jpg",
			fmt.Sprintf("season%02d-poster.jpg", season),
		}
	}
	return []string{"movie.nfo", "poster.jpg", "fanart.jpg"}
}

// WriteDir 把元数据与图片原子落地到 root/dirRel 目录。
// 幂等：内容相同不重写；任何失败不产生半截文件。
func WriteDir(root, dirRel string, c Card, locked map[string]string) (WriteResult, error) {
	var res WriteResult
	if strings.TrimSpace(c.Title) == "" {
		return res, ErrEmptyCard
	}
	rel, err := safeRel(dirRel)
	if err != nil {
		return res, err
	}
	dir := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}
	c = ApplyLocks(c, locked)

	type item struct {
		name string
		data []byte
	}
	var items []item
	switch {
	case c.Kind == "series" || c.Kind == "tv":
		items = append(items, item{"tvshow.nfo", TVShowNFO(c)})
		if len(c.Poster) > 0 {
			season := c.Season
			if season < 1 {
				season = 1
			}
			items = append(items,
				item{"poster.jpg", c.Poster},
				item{fmt.Sprintf("season%02d-poster.jpg", season), c.Poster},
			)
		}
		if len(c.Fanart) > 0 {
			items = append(items, item{"fanart.jpg", c.Fanart})
		}
		if c.Season >= 1 && c.Episode >= 1 {
			items = append(items, item{fmt.Sprintf("S%02dE%02d.nfo", c.Season, c.Episode), EpisodeNFO(c)})
		}
	default:
		items = append(items, item{"movie.nfo", MovieNFO(c)})
		if len(c.Poster) > 0 {
			items = append(items, item{"poster.jpg", c.Poster})
		}
		if len(c.Fanart) > 0 {
			items = append(items, item{"fanart.jpg", c.Fanart})
		}
	}

	for _, it := range items {
		changed, err := writeAtomicFile(dir, it.name, it.data)
		if err != nil {
			return res, err
		}
		if changed {
			res.Written = append(res.Written, it.name)
		} else {
			res.Skipped = append(res.Skipped, it.name)
		}
	}
	return res, nil
}

func safeRel(rel string) (string, error) {
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
	clean := path.Clean(rel)
	if clean == "." || clean == "" || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("metadata: 非法相对目录 %q", rel)
	}
	return clean, nil
}

// writeAtomicFile 原子写文件：临时文件 + fsync + rename；内容相同返回 changed=false。
func writeAtomicFile(dir, name string, data []byte) (changed bool, err error) {
	full := filepath.Join(dir, name)
	if old, err := os.ReadFile(full); err == nil && string(old) == string(data) {
		return false, nil
	}
	tmp := filepath.Join(dir, "."+name+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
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
	return true, nil
}
