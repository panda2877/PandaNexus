package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"pandanexus/internal/strm"
)

// Options 是探测的公共参数。默认值见 DefaultOptions。
type Options struct {
	UA       string
	Cookie   string // 空 = 不带 Cookie（M-6「不带 Cookie 直接 curl」对照）
	Token    string // Emby X-Emby-Token
	Range    string // 空 = 不带 Range；"none" 同空
	Timeout  time.Duration
	NoFollow bool // true = 不跟随重定向，只看首个响应（看 Emby 302）
	MaxBody  int64
}

// DefaultOptions 给出一组保守默认值：短超时、只读小范围、不跟随重定向。
func DefaultOptions() Options {
	return Options{
		UA:       "PandaNexus-Probe/0.1",
		Range:    "bytes=0-1023",
		Timeout:  15 * time.Second,
		NoFollow: true,
		MaxBody:  4096,
	}
}

// LinkResult 是一次 URL 探测的结果（全部脱敏）。
type LinkResult struct {
	URLMasked      string   `json:"url_masked"`
	Chain          []string `json:"chain,omitempty"` // 跟随重定向时的链路（脱敏）
	Status         int      `json:"status"`
	LocationRaw    string   `json:"-"` // 原始 Location（含直链原值，绝不进 JSON/日志）
	LocationMasked string   `json:"location_masked,omitempty"`
	ContentType    string   `json:"content_type,omitempty"`
	ContentLength  int64    `json:"content_length,omitempty"`
	ContentRange   string   `json:"content_range,omitempty"`
	AcceptRanges   string   `json:"accept_ranges,omitempty"`
	RequestedRange string   `json:"requested_range,omitempty"`
	ElapsedMS      int64    `json:"elapsed_ms"`
	BodyPrefix     string   `json:"body_prefix,omitempty"`
	FailureKind    string   `json:"failure_kind,omitempty"`
	Err            string   `json:"err,omitempty"`
}

// ProbeURL 对单个 URL 做一次只读探测。
func ProbeURL(ctx context.Context, rawURL string, opts Options) LinkResult {
	res := LinkResult{URLMasked: Mask(rawURL), RequestedRange: opts.Range}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.MaxBody <= 0 {
		opts.MaxBody = 4096
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), nil)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	if opts.UA != "" {
		req.Header.Set("User-Agent", opts.UA)
	}
	if opts.Cookie != "" {
		req.Header.Set("Cookie", opts.Cookie)
	}
	if opts.Token != "" {
		req.Header.Set("X-Emby-Token", opts.Token)
	}
	if opts.Range != "" && opts.Range != "none" {
		req.Header.Set("Range", opts.Range)
	}

	client := &http.Client{Timeout: opts.Timeout}
	if opts.NoFollow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			res.Chain = append(res.Chain, Mask(r.URL.String()))
			if len(via) >= 5 {
				return errors.New("probe: 重定向超过 5 跳")
			}
			return nil
		}
	}

	start := time.Now()
	resp, err := client.Do(req)
	res.ElapsedMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Err = err.Error()
		res.FailureKind = strm.FailureUnknown // 超时/网络错误不算失效（BR-5 §4.1）
		return res
	}
	defer resp.Body.Close()

	res.Chain = append(res.Chain, Mask(resp.Request.URL.String()))
	res.Status = resp.StatusCode
	res.ContentType = resp.Header.Get("Content-Type")
	res.ContentLength = resp.ContentLength
	res.ContentRange = resp.Header.Get("Content-Range")
	res.AcceptRanges = resp.Header.Get("Accept-Ranges")
	if loc := resp.Header.Get("Location"); loc != "" {
		res.LocationRaw = loc
		res.LocationMasked = Mask(loc)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, opts.MaxBody))
	res.BodyPrefix = snippet(body)
	res.FailureKind = strm.ClassifyFailure(resp.StatusCode, string(body))
	return res
}

// Playable 判断这次探测是否说明「可拉流」（BR-5 验收口径：媒体内容，不是网页）。
func (r LinkResult) Playable() bool {
	if r.Err != "" {
		return false
	}
	if r.Status != http.StatusOK && r.Status != http.StatusPartialContent {
		return false
	}
	ct := strings.ToLower(r.ContentType)
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/json") {
		return false // BR-5.3：返回的必须是媒体内容而不是网页
	}
	return true
}

// RangeOK 判断 Range 请求是否得到 206（拖动/续播依赖）。
func (r LinkResult) RangeOK() bool {
	if r.RequestedRange == "" || r.RequestedRange == "none" {
		return false
	}
	return r.Status == http.StatusPartialContent && r.ContentRange != ""
}

// Verdict 给出这次探测的中文结论。
func (r LinkResult) Verdict() string {
	switch {
	case r.Err != "":
		return "探测失败（网络/超时）：" + r.Err
	case r.Status == http.StatusMovedPermanently || r.Status == http.StatusFound ||
		r.Status == http.StatusTemporaryRedirect || r.Status == http.StatusPermanentRedirect:
		return fmt.Sprintf("重定向 %d → %s", r.Status, r.LocationMasked)
	case r.Playable() && r.RangeOK():
		return fmt.Sprintf("可拉流（%d + Range 206）", r.Status)
	case r.Playable():
		return fmt.Sprintf("可拉流（%d，无 Range 206）", r.Status)
	default:
		return fmt.Sprintf("不可拉流（%d，失败分类 %s）", r.Status, r.FailureKind)
	}
}

func snippet(b []byte) string {
	s := strings.ReplaceAll(string(b), "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
