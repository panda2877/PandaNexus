package metadata

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ErrEmptyCard 表示卡片没有标题等核心字段——宁可失败也绝不写空元数据（BR-4 §5）。
var ErrEmptyCard = errors.New("metadata: 卡片标题为空，拒绝写入空元数据")

// WriteResult 是一次落地结果。
type WriteResult struct {
	Written []string // 本次实际写入（内容有变化）的文件
	Skipped []string // 内容相同、跳过的文件
	// AssetErrors 是附加图片（logo / 剧照 / 演员头像）落地失败的记录。
	// 附加图片失败**不影响** nfo / poster / fanart 的落地（BR-4 §3 可选落地项的降级口径）：
	// 刮削仍算成功，这里只留失败痕迹供统计与排查。
	AssetErrors []string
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

// SeasonDirName 返回 Emby 约定的季目录名（Season 01）。
func SeasonDirName(season int) string {
	if season < 1 {
		season = 1
	}
	return fmt.Sprintf("Season %02d", season)
}

// WriteDir 把元数据与图片原子落地到 root/dirRel 目录（分集 nfo 也写在该目录）。
// 幂等：内容相同不重写；任何失败不产生半截文件。
func WriteDir(root, dirRel string, c Card, locked map[string]string) (WriteResult, error) {
	return Write(root, dirRel, "", c, locked)
}

// Write 把元数据与图片原子落地。
//   - dirRel：条目根目录（电影目录 / 剧集根目录），tvshow.nfo / movie.nfo / 海报写在这里；
//   - episodeDir：分集 nfo 目录（剧集的 Season 目录）；为空则用 dirRel/Season NN。
//
// 幂等：内容相同不重写；任何失败不产生半截文件（临时文件 + 原子 rename）。
func Write(root, dirRel, episodeDir string, c Card, locked map[string]string) (WriteResult, error) {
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
		dir  string
		name string
		data []byte
	}
	var items []item
	switch {
	case c.Kind == "series" || c.Kind == "tv":
		items = append(items, item{dir, "tvshow.nfo", TVShowNFO(c)})
		if len(c.Poster) > 0 {
			season := c.Season
			if season < 1 {
				season = 1
			}
			items = append(items,
				item{dir, "poster.jpg", c.Poster},
				item{dir, fmt.Sprintf("season%02d-poster.jpg", season), c.Poster},
			)
		}
		if len(c.Fanart) > 0 {
			items = append(items, item{dir, "fanart.jpg", c.Fanart})
		}
		if c.Season >= 1 && c.Episode >= 1 {
			epDir := dir
			if strings.TrimSpace(episodeDir) != "" {
				relEp, err := safeRel(episodeDir)
				if err != nil {
					return res, err
				}
				epDir = filepath.Join(root, filepath.FromSlash(relEp))
			} else {
				epDir = filepath.Join(dir, SeasonDirName(c.Season))
			}
			if err := os.MkdirAll(epDir, 0o755); err != nil {
				return res, err
			}
			items = append(items, item{epDir, fmt.Sprintf("S%02dE%02d.nfo", c.Season, c.Episode), EpisodeNFO(c)})
		}
	default:
		items = append(items, item{dir, "movie.nfo", MovieNFO(c)})
		if len(c.Poster) > 0 {
			items = append(items, item{dir, "poster.jpg", c.Poster})
		}
		if len(c.Fanart) > 0 {
			items = append(items, item{dir, "fanart.jpg", c.Fanart})
		}
	}

	for _, it := range items {
		changed, err := writeAtomicFile(it.dir, it.name, it.data)
		if err != nil {
			return res, err
		}
		label := it.name
		if filepath.Base(it.dir) != filepath.Base(dir) {
			label = filepath.Join(filepath.Base(it.dir), it.name)
		}
		if changed {
			res.Written = append(res.Written, label)
		} else {
			res.Skipped = append(res.Skipped, label)
		}
	}

	// 可选落地项（BR-4 §3）：logo / 剧照 / 演员头像。
	// 与 nfo / poster / fanart 落在同一目录（复用上面的目录计算，不另算一套）；
	// 单张失败只记日志与统计，不让整次刮削失败。
	for _, a := range c.Assets() {
		target := dir
		if a.Dir != "" {
			target = filepath.Join(dir, filepath.FromSlash(a.Dir))
			if err := os.MkdirAll(target, 0o755); err != nil {
				log.Printf("metadata: 附加图片目录创建失败 %s: %v", a.label(), err)
				res.AssetErrors = append(res.AssetErrors, a.label()+": "+err.Error())
				continue
			}
		}
		changed, err := writeAtomicFile(target, a.Name, a.Data)
		if err != nil {
			log.Printf("metadata: 附加图片落地失败 %s: %v", a.label(), err)
			res.AssetErrors = append(res.AssetErrors, a.label()+": "+err.Error())
			continue
		}
		if changed {
			res.Written = append(res.Written, a.label())
		} else {
			res.Skipped = append(res.Skipped, a.label())
		}
	}
	return res, nil
}

// TargetDirs 由 .strm 相对路径推导元数据落地目录（BR-4 §3：与 .strm 同目录结构）。
//   - 电影：<根>/电影/<分类>/<片名 (年)>/*.strm → 元数据写在同目录；
//   - 剧集：<根>/剧集/<分类>/<剧名 (年)>/Season 01/*.strm → tvshow.nfo 写在剧集根目录，
//     分集 nfo 写在 Season 01 目录。
func TargetDirs(strmRel string) (dir string, episodeDir string) {
	rel := strings.TrimPrefix(strings.TrimSpace(strmRel), "/")
	if rel == "" {
		return "", ""
	}
	dir = path.Dir(rel)
	if dir == "." || dir == "/" {
		return rel, ""
	}
	if strings.HasPrefix(path.Base(dir), "Season ") {
		return path.Dir(dir), dir
	}
	return dir, ""
}

// ParseSE 从 .strm 文件名解析季/集号（如「三体 - S01E03 - 1080p.strm」→ 1,3）。
func ParseSE(strmRel string) (season int, episode int) {
	base := path.Base(strings.TrimSpace(strmRel))
	m := seRe.FindStringSubmatch(base)
	if len(m) < 3 {
		return 0, 0
	}
	s, err1 := strconv.Atoi(m[1])
	e, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	return s, e
}

// seRe 匹配 SxxExx 形式的季集号。
var seRe = regexp.MustCompile(`(?i)S(\d{1,3})E(\d{1,3})`)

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
