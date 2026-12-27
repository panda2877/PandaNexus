package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// handlePlayRedirect 是 302 换链端点（BR-5 方案 1+2）。
//
// 路径：GET /play/{pickcode}
//   - 公开（不需要中枢会话）：客户端拿到的 .strm = 这个地址，带的是播放器自己的 UA；
//   - 端点按**当次请求的 UA** 调 115 取链（M-6：直链 f=1 绑定取链 UA），302 到 CDN；
//   - 客户端随后**直连 CDN**，播放流量不经中枢（BR-5 §1 / BR-R6）；
//   - 同一 UA 连续命中 ≥2 次且没出现过别的 UA → 把直链回写进 .strm（mode=direct），下次不经中枢；
//   - 见到第二个 UA → 永久只走 302 换链（不回写）。
func (s *Server) handlePlayRedirect(w http.ResponseWriter, r *http.Request) {
	pickcode := r.PathValue("pickcode")
	if pickcode == "" {
		http.Error(w, "缺少 pickcode", http.StatusNotFound)
		return
	}
	if s.library == nil {
		http.Error(w, "换链端点未就绪（缺少网盘凭据或媒体库配置）", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	target, err := s.library.ResolveRedirect(ctx, pickcode, r.UserAgent())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "未收录该 pickcode", http.StatusNotFound)
			return
		}
		http.Error(w, "取链失败", http.StatusBadGateway)
		return
	}
	if target.URL == "" {
		http.Error(w, "取链失败", http.StatusBadGateway)
		return
	}
	// 客户端直连 115 CDN；不缓存 302，避免播放器缓存住会过期的直链。
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.URL, http.StatusFound)
}
