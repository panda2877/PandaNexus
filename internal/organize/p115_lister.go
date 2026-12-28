package organize

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
)

// P115Lister 通过 115 webapi 列出待整理目录下的媒体文件（真实 Lister 实现）。
type P115Lister struct {
	mover    *P115Mover
	inboxDir string
	inboxCID string
}

// NewP115Lister 构造 115 目录列举适配器；inboxDir 默认 "待整理"，inboxCID 非空且 != "0" 时直接按 cid 列目录。
func NewP115Lister(mover *P115Mover, inboxDir, inboxCID string) *P115Lister {
	dir := strings.TrimSpace(inboxDir)
	if dir == "" {
		dir = "待整理"
	}
	if clean, err := cleanP115Path(dir); err == nil {
		dir = clean
	}
	return &P115Lister{
		mover:    mover,
		inboxDir: dir,
		inboxCID: strings.TrimSpace(inboxCID),
	}
}

// List 列出 dir 下的媒体文件（跳过目录与非媒体文件，按名称稳定排序）。
// Path 返回 <清理后的 dir>/<name> 形式，正好被 P115Mover.Move 的 InboxCID 快捷路径命中。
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
	cid := ""
	if cleanDir == l.inboxDir && l.inboxCID != "" && l.inboxCID != "0" {
		cid = l.inboxCID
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
		cid = resolved
	}
	entries, err := l.mover.listByCID(ctx, cid)
	if err != nil {
		return nil, err
	}
	out := make([]InboxEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir || !IsMediaFile(e.Name) {
			continue
		}
		out = append(out, InboxEntry{Path: path.Join(cleanDir, e.Name), Name: e.Name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
