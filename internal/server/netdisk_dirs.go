// netdisk_dirs.go 115 目录浏览 API（只读）+ /netdisk 页「115 目录选择」区块（LitePan/OpenList 模式）：
//   - GET /api/v1/netdisk/p115/dirs?parent_cid=… → 当前层级的目录列表（懒加载）；
//   - POST /netdisk/p115/dir（form: slot=cid&path）→ 选定值存 app_setting，303 回 /netdisk。
//
// 列目录复用 internal/netdisk 的 ListDir（不复制请求逻辑）；节流与 organize 整理共用同一 Pacer。
package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"pandanexus/internal/organize"
)

// p115DirItem 是目录浏览 API 返回的一个目录条目。
type p115DirItem struct {
	CID         string `json:"cid"`
	Name        string `json:"name"`
	HasChildren bool   `json:"has_children"`
}

// handleAPIOp115Dirs GET /api/v1/netdisk/p115/dirs?parent_cid=<cid> — 浏览 115 目录（只读）。
// 无凭据 / 冷却 / 风控都返回 HTTP 200 + state=false（前端展示即可）。
func (s *Server) handleAPIOp115Dirs(w http.ResponseWriter, r *http.Request) {
	parent := strings.TrimSpace(r.URL.Query().Get("parent_cid"))
	if parent == "" {
		parent = "0"
	}
	if s.cred == nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "error": "未绑定 115 凭据"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if s.p115InCooldown(ctx) {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "error": organize.ErrP115Cooling.Error()})
		return
	}
	cookie, err := s.cred.GetCookie(ctx, "p115")
	if err != nil || strings.TrimSpace(cookie) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "error": "未绑定 115 凭据"})
		return
	}
	// 读节流：与 organize mover 共用同一 Pacer（两个入口共享节奏才不会击穿）。
	if err := s.p115Pacer().Wait(ctx, false); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "error": err.Error()})
		return
	}
	entries, err := s.p115.ListDir(ctx, cookie, parent)
	if err != nil {
		// 命中风控特征：升级冷却 + 凭据标 rate_limited（与 organize 整理同一行为）。
		if errors.Is(err, organize.ErrP115RateLimited) || errors.Is(err, organize.ErrP115Cooling) {
			s.p115OnRateLimit(ctx, err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "error": err.Error()})
		return
	}
	items := make([]p115DirItem, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		// has_children：ListDir 未返回该字段，懒加载语义下统一置 true——
		// 空目录点进去列表为空，自然收敛（真实口径待真机校准）。
		items = append(items, p115DirItem{CID: e.ID, Name: e.Name, HasChildren: true})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"state": true, "cid": parent, "items": items})
}

// handleP115DirPick POST /netdisk/p115/dir — 选定目录存 app_setting（slot=download|inbox|library）。
func (s *Server) handleP115DirPick(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	slot := strings.TrimSpace(r.FormValue("slot"))
	cid := strings.TrimSpace(r.FormValue("cid"))
	path := strings.TrimSpace(r.FormValue("path"))
	if s.st == nil {
		http.Error(w, "存储不可用", http.StatusServiceUnavailable)
		return
	}
	if err := s.p115SetDirSetting(r.Context(), slot, cid, path); err != nil {
		http.Redirect(w, r, "/netdisk?msg="+urlQueryEscape("保存失败: "+err.Error()), http.StatusSeeOther)
		return
	}
	label := p115SlotLabel(slot)
	http.Redirect(w, r, "/netdisk?msg="+urlQueryEscape(label+"已更新: "+pathOrCID(path, cid)), http.StatusSeeOther)
}

func p115SlotLabel(slot string) string {
	switch slot {
	case p115SlotDownload:
		return "云下载目录"
	case p115SlotInbox:
		return "待整理目录"
	case p115SlotLibrary:
		return "已整理目录"
	}
	return "目录"
}

func pathOrCID(path, cid string) string {
	if path != "" {
		return path + "（cid " + cid + "）"
	}
	return "cid " + cid
}

// urlQueryEscape 是 query 值的最小转义（只用于 303 回跳的 msg 参数）。
func urlQueryEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			const hex = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xF])
		}
	}
	return b.String()
}
