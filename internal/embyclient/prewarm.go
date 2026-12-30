// prewarm.go 是 BR-5.8「起播探测预热」的 Emby 侧调用。
//
// 背景（2026-12-31 实测结论，见 docs/tech/br-05-library-playback.md §17）：
//   - Emby 4.10 完全不读 nfo 里的 <fileinfo>/<streamdetails>，只把它们当普通文本忽略；
//   - Emby 对 http .strm 的媒体探测是**惰性**的：扫库只建条目（MediaStreams 为空），
//     第一次取 PlaybackInfo（= 用户第一次起播）时才沿 302 自己 ffprobe 一次（实测 3.36s），
//     结果永久缓存进 Emby 库，之后每次起播都是 15ms 级，不重复探测；
//   - 所以「预热」不是写 nfo，而是入库/扫库后由中枢主动调一次 PlaybackInfo，
//     把那一次 3.4s 探测从用户首次起播前移到入库之后（用户侧首次起播即命中缓存）。
//
// 受限速约束（BR-R1）：预热本身会经 Emby 到 115 探一次（每条一次），调用方须串行/限速。
package embyclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	usersPath        = "/Users"
	userItemsPath    = "/Users/%s/Items"
	playbackInfoPath = "/Items/%s/PlaybackInfo"
)

// 预热默认值：实测 Emby 扫库约 1s 内出新条目，首次探测约 3.4s。
const (
	// PrewarmDefaultWait 是等待条目出现在 Emby 库里的默认最长时间。
	PrewarmDefaultWait = 20 * time.Second
	// PrewarmDefaultInterval 是默认轮询间隔。
	PrewarmDefaultInterval = 1 * time.Second
	// prewarmProbeTimeout 是单次 PlaybackInfo（触发 Emby 探测）的超时上限。
	prewarmProbeTimeout = 45 * time.Second
)

// PrewarmOptions 控制 PrewarmPath 的等待与轮询。
type PrewarmOptions struct {
	// Wait 是等待条目出现在 Emby 库里的最长时间（/Library/Refresh 是异步扫库）；
	// <=0 用 PrewarmDefaultWait。
	Wait time.Duration
	// Interval 是轮询间隔；<=0 用 PrewarmDefaultInterval。
	Interval time.Duration
	// ItemTypes 是 Emby 查询的条目类型过滤；空用 "Movie,Episode"。
	ItemTypes string
}

// ItemPath 把中枢的 strm_rel_path 换成 Emby 侧看到的 item Path（挂载前缀 + 相对路径）。
//
//	mount="/media"、rel="电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm"
//	→ "/media/电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm"
func ItemPath(mount, rel string) string {
	m := strings.TrimRight(strings.TrimSpace(mount), "/")
	if m == "" {
		m = "/media"
	}
	r := strings.TrimPrefix(strings.TrimSpace(rel), "/")
	if r == "" {
		return m
	}
	return path.Join(m, r)
}

// PrewarmPath 让 Emby 提前对该 http .strm 做一次媒体探测并将结果缓存进 Emby 库。
//
// 流程：GET /Users 取首个用户 → 按 Path 查条目（扫库是异步的，条目可能还没出现，轮询到 Wait 为止）
// → POST /Items/{id}/PlaybackInfo 触发探测（首次约 3.4s，已缓存时约 15ms）。
//
// 失败（条目不在库里 / Emby 不可达 / 探测失败）只返回错误：预热是入库后的旁路动作，
// 调用方只记降级日志，不改条目状态、不影响 .strm 与入库结果。
func (c *Client) PrewarmPath(ctx context.Context, itemPath string, opts PrewarmOptions) error {
	if c == nil {
		return fmt.Errorf("embyclient: 客户端未初始化")
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return fmt.Errorf("embyclient: 未配置 emby.base_url")
	}
	itemPath = strings.TrimSpace(itemPath)
	if itemPath == "" {
		return fmt.Errorf("embyclient: 预热缺少条目路径")
	}
	wait := opts.Wait
	if wait <= 0 {
		wait = PrewarmDefaultWait
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = PrewarmDefaultInterval
	}
	types := strings.TrimSpace(opts.ItemTypes)
	if types == "" {
		types = "Movie,Episode"
	}

	uid, err := c.userID(ctx)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(wait)
	for {
		id, ferr := c.findItemByPath(ctx, uid, itemPath, types)
		if ferr != nil {
			return ferr
		}
		if id != "" {
			return c.probeItem(ctx, uid, id)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("embyclient: 预热超时：Emby 库里 %s 未出现（等 %s）", itemPath, wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// userID 取 Emby 的首个用户 Id（预热调 PlaybackInfo 需要 UserId）。
func (c *Client) userID(ctx context.Context) (string, error) {
	body, err := c.getJSON(ctx, usersPath, c.timeoutClient(0))
	if err != nil {
		return "", err
	}
	var users []struct {
		Id   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := json.Unmarshal(body, &users); err != nil {
		return "", fmt.Errorf("embyclient: 解析 %s 响应失败: %w", usersPath, err)
	}
	for _, u := range users {
		if strings.TrimSpace(u.Id) != "" {
			return u.Id, nil
		}
	}
	return "", fmt.Errorf("embyclient: %s 没有可用用户", usersPath)
}

// findItemByPath 按 Path 查条目 id；没找到返回空串（不是错误，调用方会轮询等待）。
func (c *Client) findItemByPath(ctx context.Context, uid, itemPath, types string) (string, error) {
	q := url.Values{}
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", types)
	q.Set("Fields", "Path")
	q.Set("Path", itemPath)
	p := fmt.Sprintf(userItemsPath, url.PathEscape(uid)) + "?" + q.Encode()
	body, err := c.getJSON(ctx, p, c.timeoutClient(0))
	if err != nil {
		return "", err
	}
	var res struct {
		Items []struct {
			Id   string `json:"Id"`
			Path string `json:"Path"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("embyclient: 解析条目查询响应失败: %w", err)
	}
	// 优先精确匹配 Path；Emby 的 Path 过滤一般已经是一对一，这里再兜一层。
	for _, it := range res.Items {
		if strings.TrimSpace(it.Id) != "" && strings.TrimSpace(it.Path) == itemPath {
			return it.Id, nil
		}
	}
	for _, it := range res.Items {
		if strings.TrimSpace(it.Id) != "" {
			return it.Id, nil
		}
	}
	return "", nil
}

// probeItem 调 POST /Items/{id}/PlaybackInfo 触发 Emby 的媒体探测（UserId 放 body，不放 URL）。
func (c *Client) probeItem(ctx context.Context, uid, itemID string) error {
	p := fmt.Sprintf(playbackInfoPath, url.PathEscape(itemID))
	payload, _ := json.Marshal(map[string]string{"UserId": uid})
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	hc := c.timeoutClient(prewarmProbeTimeout)
	pctx, cancel := context.WithTimeout(ctx, prewarmProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodPost, base+p, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("embyclient: 构造 %s 请求失败: %w", p, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.APIKey)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("embyclient: 请求 %s 失败: %w", p, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		if snippet := c.scrub(b); snippet != "" {
			return fmt.Errorf("embyclient: %s 返回 HTTP %d: %s", p, resp.StatusCode, snippet)
		}
		return fmt.Errorf("embyclient: %s 返回 HTTP %d", p, resp.StatusCode)
	}
	return checkPlaybackMediaInfo(p, resp.Body)
}

// checkPlaybackMediaInfo 校验 PlaybackInfo 响应里 Emby 是否真的拿到了媒体信息。
//
// 实测（2026-12-31）：.strm 指向的直链被 115 拒绝（403）时，PlaybackInfo 仍返回 HTTP 200，
// 但 MediaSources 为空（或 RunTimeTicks=0 / MediaStreams 为空）——此时 Emby 没有任何媒体信息，
// 预热实际没生效。不能让 HTTP 200 冒充成功，否则批量回填会把“探失败”当“成功”。
func checkPlaybackMediaInfo(p string, body io.Reader) error {
	b, err := io.ReadAll(io.LimitReader(body, 4<<20))
	if err != nil {
		return fmt.Errorf("embyclient: 读取 %s 响应失败: %w", p, err)
	}
	var pi struct {
		MediaSources []struct {
			RunTimeTicks json.RawMessage   `json:"RunTimeTicks"`
			MediaStreams []json.RawMessage `json:"MediaStreams"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(b, &pi); err != nil {
		return fmt.Errorf("embyclient: 解析 %s 响应失败: %w", p, err)
	}
	for _, ms := range pi.MediaSources {
		if len(ms.MediaStreams) > 0 {
			return nil
		}
		t := strings.Trim(strings.TrimSpace(string(ms.RunTimeTicks)), `"`)
		if t != "" && t != "0" && t != "null" {
			return nil
		}
	}
	return fmt.Errorf("embyclient: 预热未生效：%s 返回 HTTP 200 但 MediaSources 为空（Emby 未取到 RunTimeTicks/MediaStreams，可能 .strm 直链探测失败）", p)
}

// getJSON 发 GET 请求并把响应体读回来（限 2MB，避免异常大响应）。
func (c *Client) getJSON(ctx context.Context, p string, hc *http.Client) ([]byte, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+p, nil)
	if err != nil {
		return nil, fmt.Errorf("embyclient: 构造请求失败: %w", err)
	}
	if c.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.APIKey)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embyclient: 请求 %s 失败: %w", strings.SplitN(p, "?", 2)[0], err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		if snippet := c.scrub(b); snippet != "" {
			return nil, fmt.Errorf("embyclient: %s 返回 HTTP %d: %s", strings.SplitN(p, "?", 2)[0], resp.StatusCode, snippet)
		}
		return nil, fmt.Errorf("embyclient: %s 返回 HTTP %d", strings.SplitN(p, "?", 2)[0], resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// timeoutClient 返回带指定超时的客户端：注入了测试客户端（c.HTTP 非 nil）就用它，
// 否则按 timeout 新建（<=0 用 defaultTimeout）——探测耗时远超普通调用的 10s 默认超时。
func (c *Client) timeoutClient(timeout time.Duration) *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &http.Client{Timeout: timeout}
}
