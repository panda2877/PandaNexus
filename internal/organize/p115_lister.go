package organize

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
)

// DefaultMaxSubdirDepth 是待整理目录递归扫描的最大子目录层级缺省值（真实 115 待整理目录是嵌套结构）。
const DefaultMaxSubdirDepth = 3

// P115Lister 通过 115 webapi 列出待整理目录下的媒体文件（真实 Lister 实现）。
type P115Lister struct {
	mover    *P115Mover
	inboxDir string
	inboxCID string
	maxDepth int // 最大子目录层级；0 = 仅顶层文件
}

// NewP115Lister 构造 115 目录列举适配器；inboxDir 默认 "待整理"，inboxCID 非空且 != "0" 时直接按 cid 列目录。
// maxDepth 表示相对待整理目录的最大子目录层级：<=0 表示仅顶层文件（兼容旧行为），默认值由配置给 3。
func NewP115Lister(mover *P115Mover, inboxDir, inboxCID string, maxDepth int) *P115Lister {
	dir := strings.TrimSpace(inboxDir)
	if dir == "" {
		dir = "待整理"
	}
	if clean, err := cleanP115Path(dir); err == nil {
		dir = clean
	}
	if maxDepth < 0 {
		maxDepth = 0
	}
	return &P115Lister{
		mover:    mover,
		inboxDir: dir,
		inboxCID: strings.TrimSpace(inboxCID),
		maxDepth: maxDepth,
	}
}

// isHiddenP115Dir 判断目录名是否为应跳过的隐藏/系统目录（. / @ 前缀、# 前缀如 #recycle）。
func isHiddenP115Dir(name string) bool {
	if name == "" {
		return true
	}
	switch name[0] {
	case '.', '@', '#':
		return true
	}
	return false
}

// List 递归列出 dir 下（限 maxDepth 层子目录）的媒体文件，跳过隐藏目录与非媒体文件，按 Path 升序稳定排序。
// Path 返回 <清理后的 dir>/<相对子路径>/<name> 形式（Name 始终是 base 文件名）；
// 同一次 List 内对同一 cid 做缓存并记录已访问 cid 防循环。
// 中途遇风控/冷却错误直接中止整次 List 返回该错误（不返回部分结果）。
func (l *P115Lister) List(ctx context.Context, dir string) ([]InboxEntry, error) {
	if l == nil || l.mover == nil {
		return nil, errors.New("organize: 115 lister 未配置")
	}
	if err := l.mover.checkBlocked(ctx); err != nil {
		return nil, ErrP115Cooling
	}
	if strings.TrimSpace(dir) == "" {
		dir = l.inboxDir
	}
	cleanDir, err := cleanP115Path(dir)
	if err != nil {
		return nil, err
	}
	rootCID := ""
	if cleanDir == l.inboxDir && l.inboxCID != "" && l.inboxCID != "0" {
		rootCID = l.inboxCID
	} else {
		cookie, err := l.mover.resolveCookie(ctx)
		if err != nil {
			return nil, err
		}
		resolved, found, err := l.mover.findDir(ctx, cookie, cleanDir)
		if err != nil {
			return nil, err
		}
		if !found {
			return []InboxEntry{}, nil
		}
		rootCID = resolved
	}

	out := []InboxEntry{}
	cache := map[string][]p115ListEntry{}
	visited := map[string]bool{}

	var walk func(cid, relPath string, depth int) error
	walk = func(cid, relPath string, depth int) error {
		if err := l.mover.checkBlocked(ctx); err != nil {
			return ErrP115Cooling
		}
		if visited[cid] {
			return nil
		}
		visited[cid] = true
		entries, ok := cache[cid]
		if !ok {
			var err error
			entries, err = l.mover.listByCID(ctx, cid)
			if err != nil {
				return err
			}
			cache[cid] = entries
		}
		for _, e := range entries {
			if e.IsDir {
				if isHiddenP115Dir(e.Name) || depth >= l.maxDepth {
					continue
				}
				if err := walk(e.ID, path.Join(relPath, e.Name), depth+1); err != nil {
					return err
				}
				continue
			}
			if !IsMediaFile(e.Name) {
				continue
			}
			out = append(out, InboxEntry{
				Path: path.Join(cleanDir, relPath, e.Name),
				Name: e.Name,
			})
		}
		return nil
	}
	if err := walk(rootCID, "", 0); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
