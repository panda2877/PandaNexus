package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/config"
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

// embyPickTTL 是正向缓存（token 有效且条目可见可播）的时间；
// embyPickNegTTL 是负向缓存（token 无效 / item 不可见 / 非本库条目 / 上游错误）的时间，防止随机 ID 放大打爆 Emby API。
const (
	embyPickTTL        = 5 * time.Minute
	embyPickNegTTL     = 30 * time.Second
	embyPickMaxEntries = 4096
)

type embyPickEntry struct {
	pickcode string
	ok       bool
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
	// 必须先验证调用方持有有效 Emby 用户凭证，防止匿名遍历 item id 拖走全库直链。
	token := embyTokenFromRequest(r)
	if token == "" {
		return false
	}
	pick, ok := s.embyPickcode(r.Context(), id, token)
	if !ok {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	base := playBaseForRequest(s.cfg.PlayBaseURL(), strings.TrimSpace(s.cfg.Playback.BaseURL) != "", r, s.cfg.Playback.TrustedProxies)
	http.Redirect(w, r, base+"/"+url.PathEscape(pick), http.StatusFound)
	return true
}

// playBaseForRequest 按当次请求的 Host 派生 302 换链端点前缀（BR-5 W-5）。
//
//   - explicit=false（未显式配置 playback.base_url）→ 原样返回 cfgBase，行为与旧版完全一致；
//   - explicit=true → 用当次请求派生的 scheme+host 替换配置的 scheme+host，path 沿用配置（通常 /play）；
//   - 派生结果与配置等价（scheme+host 相同）→ 直接返回 cfgBase 原值。
//
// trustedProxies 是可信代理白名单（playback.trusted_proxies）：仅直连对端命中白名单时才采信
// X-Forwarded-Host / X-Forwarded-Proto，否则忽略转发头、回退 r.Host（BR-5 待办 #5）。
//
// 目的：显式配置了公网入口时，局域网客户端也能拿到内网地址，不必绕公网回连。
func playBaseForRequest(cfgBase string, explicit bool, r *http.Request, trustedProxies []string) string {
	base := strings.TrimRight(strings.TrimSpace(cfgBase), "/")
	if !explicit || base == "" {
		return base
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return base
	}
	host, scheme, ok := parseForwardedHost(r, trustedProxies)
	if !ok {
		return base
	}
	if scheme == "" {
		scheme = u.Scheme
	}
	if scheme == u.Scheme && host == u.Host {
		return base
	}
	return scheme + "://" + host + strings.TrimRight(u.Path, "/")
}

// parseForwardedHost 解析当次请求的对外 host 与 scheme（BR-5 W-5 / 待办 #5）。
//
// 安全口径：
//   - 只有直连对端 RemoteAddr 命中 trustedProxies（CIDR 或单个 IP）时才采信转发头；
//     直连客户端（RemoteAddr 不在白名单）伪造的 X-Forwarded-Host / X-Forwarded-Proto 一律忽略，
//     回退 r.Host；
//   - 多跳代理链：是否采信只看「离我们最近的一跳」RemoteAddr，X-Forwarded-For 左侧任意值
//     可由客户端伪造，不参与信任判定（forwardedClientIP 仅从右往左跳过可信代理定位真实客户端）；
//   - 白名单为空或配置非法 → 一律不信任（fail closed）。
//
// 字段口径：
//   - host：可信代理场景优先 X-Forwarded-Host（逗号列表取第一项，只取 host 部分，端口原样保留）；
//     缺省或非法时回退 r.Host；
//   - scheme：可信代理场景取 X-Forwarded-Proto（逗号列表取第一项）；非 http/https 视为缺省
//     （调用方沿用配置 scheme）。
//
// ok=false 表示拿不到可用 host。
func parseForwardedHost(r *http.Request, trustedProxies []string) (host, scheme string, ok bool) {
	if r == nil {
		return "", "", false
	}
	if trustForwardedHeaders(r, trustedProxies) {
		host = normalizeHost(firstForwardedValue(r.Header.Get("X-Forwarded-Host")))
		scheme = strings.ToLower(firstForwardedValue(r.Header.Get("X-Forwarded-Proto")))
		if scheme != "http" && scheme != "https" {
			scheme = ""
		}
	}
	if host == "" {
		host = normalizeHost(r.Host)
	}
	if host == "" {
		return "", "", false
	}
	return host, scheme, true
}

// trustForwardedHeaders 判断是否采信本次请求的转发头：仅当直连对端 RemoteAddr 命中可信代理白名单。
// 非法白名单配置按 fail closed 处理（视为不可信）。
func trustForwardedHeaders(r *http.Request, trustedProxies []string) bool {
	if r == nil || len(trustedProxies) == 0 {
		return false
	}
	nets, err := config.ParseTrustedProxies(trustedProxies)
	if err != nil {
		return false
	}
	return config.IsTrustedProxyAddr(r.RemoteAddr, nets)
}

// forwardedClientIP 从 X-Forwarded-For 按安全口径（右→左）定位客户端 IP：
//   - RemoteAddr 不在可信代理白名单 → 不采信 XFF，直接返回直连对端 IP；
//   - RemoteAddr 可信 → 从右往左跳过白名单内的代理跳，第一个不在白名单的地址即真实客户端；
//   - 全部跳都在白名单内时返回最左项（最外层代理看到的来源），无 XFF 时返回 RemoteAddr。
//
// 注意：该结果只用于观测/日志语义，不参与「是否采信 X-Forwarded-Host/Proto」的判定（只看 RemoteAddr）。
func forwardedClientIP(r *http.Request, trustedProxies []string) string {
	if r == nil {
		return ""
	}
	nets, err := config.ParseTrustedProxies(trustedProxies)
	if err != nil {
		nets = nil
	}
	if !config.IsTrustedProxyAddr(r.RemoteAddr, nets) {
		if ip := config.ParseRemoteAddrIP(r.RemoteAddr); ip != nil {
			return ip.String()
		}
		return ""
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				hops = append(hops, p)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		if config.IsTrustedProxyAddr(hops[i], nets) {
			continue
		}
		return hops[i]
	}
	if len(hops) > 0 {
		return hops[0]
	}
	if ip := config.ParseRemoteAddrIP(r.RemoteAddr); ip != nil {
		return ip.String()
	}
	return ""
}

// firstForwardedValue 取逗号分隔列表的第一项（反向代理可能把多个值拼在一个头里）。
func firstForwardedValue(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

// normalizeHost 把头里的 host 归一：去掉 path 与 userinfo，只保留 host[:port] 的合法字符；
// 非法返回空串（调用方回退到 r.Host）。
func normalizeHost(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if i := strings.IndexAny(v, "/?#"); i >= 0 {
		v = v[:i]
	}
	if i := strings.LastIndexByte(v, '@'); i >= 0 {
		v = v[i+1:]
	}
	if v == "" {
		return ""
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '-' || c == '_' || c == ':' || c == '[' || c == ']':
		default:
			return ""
		}
	}
	return v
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

// embyTokenFromRequest 从请求中提取调用方的 Emby 用户 token。
// 优先级：X-Emby-Token 头 → Authorization: MediaBrowser Token="..."（兼容大小写/无引号）→ ?api_key=。
func embyTokenFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if t := strings.TrimSpace(r.Header.Get("X-Emby-Token")); t != "" {
		return t
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		const scheme = "mediabrowser"
		if len(auth) >= len(scheme) && strings.ToLower(auth[:len(scheme)]) == scheme {
			rest := strings.TrimSpace(auth[len(scheme):])
			for _, part := range strings.Split(rest, ",") {
				k, v, ok := strings.Cut(part, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "token") {
					continue
				}
				v = strings.TrimSpace(v)
				v = strings.Trim(v, `"'`)
				if v = strings.TrimSpace(v); v != "" {
					return v
				}
			}
		}
	}
	return strings.TrimSpace(r.URL.Query().Get("api_key"))
}

// embyPickCacheKey 缓存 key 绑定 token 指纹（sha256 前 16 字节 hex）与 itemID，
// 防止 A 用户验证通过的缓存被 B 用户或未授权者复用。
func embyPickCacheKey(itemID, token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16]) + ":" + itemID
}

// embyPickcode 用调用方的用户 token 查 Emby item 可见性并反查中枢条目的 115 pickcode（带正负短缓存）。
// 路径：Emby GET /Items?Ids={id}&Fields=Path（X-Emby-Token 头携带用户 token）
// → Path 去掉 media_mount 前缀 = strm_rel_path → media_item。
func (s *Server) embyPickcode(ctx context.Context, itemID, token string) (string, bool) {
	token = strings.TrimSpace(token)
	base := strings.TrimRight(strings.TrimSpace(s.cfg.Emby.BaseURL), "/")
	if token == "" || base == "" {
		return "", false
	}
	cacheKey := embyPickCacheKey(itemID, token)

	s.embyMu.Lock()
	if s.embyPick != nil {
		if e, ok := s.embyPick[cacheKey]; ok && time.Now().Before(e.expireAt) {
			s.embyMu.Unlock()
			return e.pickcode, e.ok
		}
	}
	s.embyMu.Unlock()

	store := func(pick string, ok bool) {
		ttl := embyPickNegTTL
		if ok {
			ttl = embyPickTTL
		}
		now := time.Now()
		s.embyMu.Lock()
		defer s.embyMu.Unlock()
		if s.embyPick == nil {
			s.embyPick = map[string]embyPickEntry{}
		} else if len(s.embyPick) >= embyPickMaxEntries {
			// 防随机 itemID 刷爆内存：先清过期项，仍超限则整体重置。
			for k, e := range s.embyPick {
				if !now.Before(e.expireAt) {
					delete(s.embyPick, k)
				}
			}
			if len(s.embyPick) >= embyPickMaxEntries {
				s.embyPick = make(map[string]embyPickEntry, 128)
			}
		}
		s.embyPick[cacheKey] = embyPickEntry{pickcode: pick, ok: ok, expireAt: now.Add(ttl)}
	}

	// Emby 没有 GET /Items/{id}（404 找不到文件）；批量查询用 GET /Items?Ids=… 并带 Fields=Path。
	// token 只放 X-Emby-Token 头，不拼进 URL query，避免泄漏进访问日志。
	q := url.Values{}
	q.Set("Ids", itemID)
	q.Set("Fields", "Path")
	u := base + "/Items?" + q.Encode()
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		store("", false)
		return "", false
	}
	req.Header.Set("X-Emby-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		store("", false)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		store("", false)
		return "", false
	}
	var body struct {
		Items []struct {
			Path string `json:"Path"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		store("", false)
		return "", false
	}
	if len(body.Items) == 0 {
		store("", false)
		return "", false
	}
	rel, ok := s.strmRelFromEmbyPath(body.Items[0].Path)
	if !ok {
		store("", false)
		return "", false
	}
	m, err := s.st.GetMediaItemByStrmRelPath(ctx, rel)
	if err != nil || m.P115Pickcode == "" {
		store("", false)
		return "", false
	}
	store(m.P115Pickcode, true)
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
