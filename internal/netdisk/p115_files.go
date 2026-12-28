package netdisk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/netdisk/m115"
)

// ErrP115API 是 115 接口返回的业务失败。
type ErrP115API struct {
	Code int
	Msg  string
}

func (e *ErrP115API) Error() string {
	return fmt.Sprintf("netdisk: 115 接口失败 code=%d msg=%q", e.Code, e.Msg)
}

// ErrCode 实现 transfer.apiCoder（业务错误码，供错误分类用）。
func (e *ErrP115API) ErrCode() int { return e.Code }

// Entry 是 115 目录中的一项（文件或目录）。
type Entry struct {
	ID       string
	ParentID string
	Name     string
	Size     int64
	PickCode string
	IsDir    bool
}

// apiBase 是 115 webapi / proapi 的默认 base（便于测试替换）。
var (
	p115WebBase = "https://webapi.115.com"
	p115ProBase = "https://proapi.115.com"
)

// webBase 返回 webapi base（WebBase 覆盖，测试用）。
func (p *P115) webBase() string {
	if p.WebBase != "" {
		return p.WebBase
	}
	return p115WebBase
}

// ListDir 列出 115 指定目录（cid 为空视为根目录 0）。
func (p *P115) ListDir(ctx context.Context, cookie, cid string) ([]Entry, error) {
	if cid == "" {
		cid = "0"
	}
	q := url.Values{
		"aid": {"1"}, "cid": {cid}, "o": {"file_name"}, "asc": {"1"},
		"offset": {"0"}, "show_dir": {"1"}, "limit": {"1150"},
		"snap": {"0"}, "natsort": {"0"}, "record_open_time": {"1"},
		"format": {"json"}, "fc_mix": {"0"},
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p.webBase()+"/files?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, "")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 列目录请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("netdisk: 列目录 HTTP %d", resp.StatusCode)
	}
	var env struct {
		State bool   `json:"state"`
		Error string `json:"error"`
		Errno any    `json:"errno"`
		Code  any    `json:"code"`
		Data  []struct {
			FID      string          `json:"fid"`
			CID      string          `json:"cid"`
			PID      string          `json:"pid"`
			Name     string          `json:"n"`
			Size     json.Number     `json:"s"`
			PickCode string          `json:"pc"`
			IsDir    json.RawMessage `json:"is_dir"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: 列目录响应解析失败: %w", err)
	}
	if !env.State && env.Error != "" {
		return nil, &ErrP115API{Code: intOf(env.Code), Msg: env.Error}
	}
	out := make([]Entry, 0, len(env.Data))
	for _, d := range env.Data {
		e := Entry{ID: d.FID, ParentID: d.PID, Name: d.Name, PickCode: d.PickCode}
		if d.CID != "" && d.CID != d.PID && (d.FID == "" || d.FID == "0") {
			e.IsDir = true
			e.ID = d.CID
		}
		if d.Size != "" {
			if v, err := d.Size.Int64(); err == nil {
				e.Size = v
			}
		}
		if len(d.IsDir) > 0 && (string(d.IsDir) == "true" || string(d.IsDir) == "1") {
			e.IsDir = true
		}
		out = append(out, e)
	}
	return out, nil
}

// DownloadInfo 是取链结果。
type DownloadInfo struct {
	FileID   string
	FileName string
	FileSize int64
	PickCode string
	URL      string
	Client   int
	OSSID    string
	// ExpireAt 是直链的失效时间（从 URL 的 t= unix 秒解析，M-6 实测）；零值 = 未知。
	ExpireAt time.Time
	// Header 是取链接口下发、访问该 URL 时应带上的头（UA / Cookie 等）。
	Header http.Header
}

// DownloadURL 按 pickcode 取直链（UA 用客户端默认 UA）。
func (p *P115) DownloadURL(ctx context.Context, cookie, pickcode string) (*DownloadInfo, error) {
	return p.DownloadURLWithUA(ctx, cookie, pickcode, "")
}

// DownloadURLWithUA 按 pickcode 取直链，并指定「播放器 UA」。
//
// M-6 实测：直链的 f=1 绑定取链时的 UA —— 取链用哪个 UA，回放就必须带哪个 UA。
// 传空串时用客户端默认 UA。
func (p *P115) DownloadURLWithUA(ctx context.Context, cookie, pickcode, ua string) (*DownloadInfo, error) {
	key := m115.GenerateKey()
	payload, err := json.Marshal(map[string]string{"pickcode": pickcode})
	if err != nil {
		return nil, err
	}
	data := m115.Encode(payload, key)
	form := url.Values{"data": {data}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST",
		p115ProBase+"/app/chrome/downurl?t="+fmt.Sprintf("%d", time.Now().Unix()),
		strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, ua)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://115.com")
	req.Header.Set("Referer", "https://115.com/")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 取链请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("netdisk: 取链 HTTP %d", resp.StatusCode)
	}
	var env struct {
		State   bool        `json:"state"`
		Code    any         `json:"code"`
		Errno   any         `json:"errno"`
		Error   string      `json:"error"`
		Message string      `json:"message"`
		Msg     string      `json:"msg"`
		Data    interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: 取链响应解析失败: %w", err)
	}
	if !env.State {
		msg := env.Error
		if msg == "" {
			msg = env.Message
		}
		if msg == "" {
			msg = env.Msg
		}
		if msg == "" {
			msg = string(body)
		}
		// 115 的业务错误码在 errno 字段（如 50015 = 文件不存在或已删除），旧接口用 code。
		code := intOf(env.Code)
		if code == 0 {
			code = intOf(env.Errno)
		}
		return nil, &ErrP115API{Code: code, Msg: msg}
	}

	var raw []byte
	switch v := env.Data.(type) {
	case string:
		dec, err := m115.Decode(v, key)
		if err != nil {
			return nil, fmt.Errorf("netdisk: 取链响应解密失败: %w", err)
		}
		raw = dec
	default:
		raw, _ = json.Marshal(v)
	}
	var infos map[string]struct {
		FileName string      `json:"file_name"`
		FileSize json.Number `json:"file_size"`
		PickCode string      `json:"pick_code"`
		URL      struct {
			URL    string `json:"url"`
			Client int    `json:"client"`
			OSSID  string `json:"oss_id"`
		} `json:"url"`
	}
	if err := json.Unmarshal(raw, &infos); err != nil {
		return nil, fmt.Errorf("netdisk: 取链数据解析失败: %w", err)
	}
	for k, info := range infos {
		if info.URL.URL == "" {
			continue
		}
		h := http.Header{}
		h.Set("User-Agent", p.UA)
		return &DownloadInfo{
			FileID:   k,
			FileName: info.FileName,
			FileSize: numInt64(info.FileSize),
			PickCode: info.PickCode,
			URL:      info.URL.URL,
			Client:   info.URL.Client,
			OSSID:    info.URL.OSSID,
			ExpireAt: ExpireFromURL(info.URL.URL),
			Header:   h,
		}, nil
	}
	return nil, &ErrP115API{Msg: "取链返回中没有可用 URL"}
}

// ExpireFromURL 从 115 直链的 t=（过期时间戳，unix 秒）解析失效时间；解析不到返回零值。
// 依据：docs/tech/br-05-library-playback.md §2.3（M-6 实测：t= 即过期时间戳）。
func ExpireFromURL(raw string) time.Time {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}
	}
	t := u.Query().Get("t")
	if t == "" {
		return time.Time{}
	}
	var sec int64
	if _, err := fmt.Sscanf(t, "%d", &sec); err != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func (p *P115) setWebHeaders(req *http.Request, cookie, ua string) {
	// ua 非空时本次请求用它（UA 绑定取链）；空则用客户端 UA。p.UA == "" 表示故意不带 UA。
	if ua == "" {
		ua = p.UA
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", "https://115.com/")
}

func numInt64(v json.Number) int64 {
	n, _ := v.Int64()
	return n
}

func intOf(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		var n int
		fmt.Sscanf(x, "%d", &n)
		return n
	}
	return 0
}

// DownloadURLAndroid 走 115 Android 客户端接口取直链（用于 M-6 对比：是否同样 UA 绑定）。
func (p *P115) DownloadURLAndroid(ctx context.Context, cookie, pickcode, ua string) (*DownloadInfo, error) {
	if ua == "" {
		ua = p.UA
	}
	key := m115.GenerateKey()
	payload, err := json.Marshal(map[string]string{"pick_code": pickcode})
	if err != nil {
		return nil, err
	}
	form := url.Values{"data": {m115.Encode(payload, key)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST",
		p115ProBase+"/android/2.0/ufile/download?t="+fmt.Sprintf("%d", time.Now().Unix()),
		strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, ua)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: android 取链请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env struct {
		State   bool   `json:"state"`
		Code    any    `json:"code"`
		Error   string `json:"error"`
		Message string `json:"message"`
		Data    any    `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: android 取链响应解析失败: %w", err)
	}
	if !env.State {
		msg := env.Error
		if msg == "" {
			msg = env.Message
		}
		return nil, &ErrP115API{Code: intOf(env.Code), Msg: msg}
	}
	s, _ := env.Data.(string)
	raw, err := m115.Decode(s, key)
	if err != nil {
		return nil, fmt.Errorf("netdisk: android 取链解密失败: %w", err)
	}
	var r struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	h := http.Header{}
	h.Set("User-Agent", ua)
	return &DownloadInfo{PickCode: pickcode, URL: r.URL, Header: h}, nil
}

// DownloadURLWeb 走 115 网页版接口取直链（GET webapi.115.com/files/download）。
// 该接口限制 ≤200MB；存在意义：验证返回的直链是否带 UA 绑定（f 参数）。
func (p *P115) DownloadURLWeb(ctx context.Context, cookie, pickcode string) (*DownloadInfo, error) {
	q := url.Values{"pickcode": {pickcode}, "dl": {"0"}}
	req, err := http.NewRequestWithContext(ctx, "GET", p.webBase()+"/files/download?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, "")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: web 取链请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env struct {
		State    bool        `json:"state"`
		Errno    any         `json:"errno"`
		Error    string      `json:"error"`
		FileURL  string      `json:"file_url"`
		FileName string      `json:"file_name"`
		FileSize json.Number `json:"file_size"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: web 取链解析失败: %v body=%q", err, truncate(string(body), 200))
	}
	if !env.State || env.FileURL == "" {
		msg := env.Error
		if msg == "" {
			msg = truncate(string(body), 200)
		}
		return nil, &ErrP115API{Code: intOf(env.Errno), Msg: msg}
	}
	h := http.Header{}
	h.Set("User-Agent", p.UA)
	return &DownloadInfo{
		FileID:   pickcode,
		FileName: env.FileName,
		FileSize: numInt64(env.FileSize),
		PickCode: pickcode,
		URL:      env.FileURL,
		Header:   h,
	}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
