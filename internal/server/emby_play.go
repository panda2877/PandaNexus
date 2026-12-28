package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Emby 入口层的直链拦截（BR-5 §1 方案 1+2 的落地方式）。
//
// 背景（2026-12-27 服务器实测，xibei16g + Emby 4.10.3）：
//   - Emby 对 `.strm` 里的 http URL **不是 302，而是由服务端 HttpClient 代理拉流**；
//   - 且 Emby 的 HttpClient **不带 User-Agent**（实测 HOP1/HOP2 均 UA=None），
//     而 115 直链 f=1 要求同 UA → Emby 代理必 403（MediaBrowser.Model.Net.HttpException: Forbidden）。
//   - Emby 的 ffprobe（Lavf/xx）反而带 UA 且跟随 302 → 探测能成功，播放不能。
//
// 因此 302 必须由**入口层**发：客户端请求 `/emby/Videos/{id}/stream?static=true...` 时，
// 中枢按 Emby item.Path 反查中枢条目 → 302 到 `<PlayBaseURL>/<pickcode>`（换链端点），
// 客户端随后拿自己的 UA 直连 115 CDN。中枢只发一个 302，不碰播放载荷。

// embyPickTTL 是 emby item id → pickcode 映射的缓存时间。
const embyPickTTL = 5 * time.Minute

type embyPickEntry struct {
	pickcode string
	expireAt time.Time
}

// embyStreamItemID 从 Emby 请求路径解析「直接播放拉流」对应的 item id。
// 命中：/Videos/{id}/stream、/Videos/{id}/stream.{ext}、/Videos/{id}/original、
//
//	/Items/{id}/Download、/Audio/{id}/stream。
//
// embyStreamItemID 从 Emby 请求路径解析「直接播放拉流」对应的 item id。
// 命中：/Videos/{id}/stream、/Videos/{id}/stream.{ext}、/Videos/{id}/original、
//
//	/Videos/{id}/original.{ext}、/Items/{id}/Download、/Audio/{id}/stream。
//
// 路径大小写不定（SenPlayer 实测发 /videos/7/original.mkv）。
func embyStreamItemID(path string) (string, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 {
		return "", false
	}
	switch strings.ToLower(parts[0]) {
	case "videos", "audio":
		leaf := strings.ToLower(parts[2])
		if strings.HasPrefix(leaf, "stream") || strings.HasPrefix(leaf, "original") {
			return parts[1], true
		}
	case "items":
		if strings.EqualFold(parts[2], "Download") {
			return parts[1], true
		}
	}
	return "", false
}

// tryEmbyDirectPlay 尝试把 Emby 的直接播放拉流请求 302 到换链端点。
// 返回 true 表示已响应（调用方不再代理）。
func (s *Server) tryEmbyDirectPlay(w http.ResponseWriter, r *http.Request, embyPath string) bool {
	if s.st == nil || strings.TrimSpace(s.cfg.PlayBaseURL()) == "" {
		return false
	}
	id, ok := embyStreamItemID(embyPath)
	if !ok {
		return false
	}
	// 拦「直接播放」的拉流请求：显式 static=true，或不含任何转码/续播参数（有些客户端不传 static）。
	// 带转码参数的请求一律交给 Emby 自己处理（我们只发 302 到原始文件，不能替它转码）。
	q := r.URL.Query()
	if !strings.EqualFold(q.Get("static"), "true") && hasTranscodeHints(q) {
		return false
	}
	pick, ok := s.embyPickcode(r.Context(), id)
	if !ok {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, strings.TrimRight(s.cfg.PlayBaseURL(), "/")+"/"+url.PathEscape(pick), http.StatusFound)
	return true
}

// hasTranscodeHints 判断请求是否带转码/续播参数。
func hasTranscodeHints(q url.Values) bool {
	for _, k := range []string{
		"VideoCodec", "AudioCodec", "TranscodingContainer", "TranscodingProtocol",
		"MaxStreamingBitrate", "StartTimeTicks", "SegmentContainer", "MinSegments",
		"BreakOnNonKeyFrames", "VideoBitrate", "AudioBitrate", "SubtitleCodec",
	} {
		if strings.TrimSpace(q.Get(k)) != "" {
			return true
		}
	}
	return false
}

// embyPickcode 用 Emby item id 反查中枢条目的 115 pickcode（带短缓存）。
// 路径：Emby GET /Items?Ids={id}&Fields=Path → Path 去掉 media_mount 前缀 = strm_rel_path → media_item。
func (s *Server) embyPickcode(ctx context.Context, itemID string) (string, bool) {
	if s.embyPick == nil {
		s.embyPick = map[string]embyPickEntry{}
	}
	s.embyMu.Lock()
	if e, ok := s.embyPick[itemID]; ok && time.Now().Before(e.expireAt) {
		s.embyMu.Unlock()
		return e.pickcode, true
	}
	s.embyMu.Unlock()

	base := strings.TrimRight(strings.TrimSpace(s.cfg.Emby.BaseURL), "/")
	key := strings.TrimSpace(s.cfg.Emby.APIKey)
	if base == "" || key == "" {
		return "", false
	}
	// Emby 没有 GET /Items/{id}（404 找不到文件）；批量查询用 GET /Items?Ids=… 并带 Fields=Path。
	u := fmt.Sprintf("%s/Items?api_key=%s&Fields=Path&Ids=%s", base, url.QueryEscape(key), url.QueryEscape(itemID))
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var body struct {
		Items []struct {
			Path string `json:"Path"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", false
	}
	if len(body.Items) == 0 {
		return "", false
	}
	rel, ok := s.strmRelFromEmbyPath(body.Items[0].Path)
	if !ok {
		return "", false
	}
	m, err := s.st.GetMediaItemByStrmRelPath(ctx, rel)
	if err != nil || m.P115Pickcode == "" {
		return "", false
	}
	s.embyMu.Lock()
	if s.embyPick == nil {
		s.embyPick = map[string]embyPickEntry{}
	}
	s.embyPick[itemID] = embyPickEntry{pickcode: m.P115Pickcode, expireAt: time.Now().Add(embyPickTTL)}
	s.embyMu.Unlock()
	return m.P115Pickcode, true
}

// strmRelFromEmbyPath 把 Emby 返回的媒体路径映射成中枢的 strm 相对路径。
// 例：media_mount=/media，Path=/media/电影/华语电影/xxx.strm → 电影/华语电影/xxx.strm。
func (s *Server) strmRelFromEmbyPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if !strings.HasSuffix(strings.ToLower(p), ".strm") {
		return "", false
	}
	mount := strings.TrimRight(strings.TrimSpace(s.cfg.Emby.MediaMount), "/")
	if mount == "" {
		mount = "/media"
	}
	prefix := mount + "/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(p, prefix)
	if rel == "" {
		return "", false
	}
	return rel, true
}
