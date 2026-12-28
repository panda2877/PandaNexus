package organize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// P115MoverConfig 是 115 移动适配器配置（BR-3 真实 Mover 实现）。
type P115MoverConfig struct {
	Cookie  string                                    // 115 web cookie（形如 "UID=...; CID=...; SEID=..."）
	Cookies func(ctx context.Context) (string, error) // 可选动态取 cookie，优先于 Cookie
	BaseURL string                                    // 默认 "https://webapi.115.com"
	Client  *http.Client
}

// P115Mover 通过 115 webapi 实现 organize.Mover（同盘移动 + 逐级建目录）。
type P115Mover struct {
	cookie  string
	cookies func(ctx context.Context) (string, error)
	baseURL string
	client  *http.Client
}

const (
	defaultP115WebAPIBase = "https://webapi.115.com"
	p115ChromeUA          = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
)

// 附属文件扩展名白名单（BR-3 §4 决策：连同主文件一次 move）。
var p115SidecarExts = map[string]bool{
	".nfo": true, ".srt": true, ".ass": true, ".ssa": true, ".sub": true,
	".idx": true, ".jpg": true, ".jpeg": true, ".png": true, ".txt": true,
}

// NewP115Mover 构造 115 移动适配器并填充默认值。
func NewP115Mover(cfg P115MoverConfig) *P115Mover {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultP115WebAPIBase
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &P115Mover{
		cookie:  strings.TrimSpace(cfg.Cookie),
		cookies: cfg.Cookies,
		baseURL: base,
		client:  client,
	}
}

// flexString 兼容 JSON 字符串或数字（115 字段有时是数字、有时是字符串）。
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, "\"") {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = flexString(v)
		return nil
	}
	*f = flexString(s)
	return nil
}

type p115ListEntry struct {
	ID    string
	Name  string
	IsDir bool
	Size  int64
}

// Move 把 115 根目录 (aid=1) 下的 src slash 路径移动到 dst。
// 幂等：目标路径已存在则 skipped=true, nil 且不发 move。
func (m *P115Mover) Move(ctx context.Context, src, dst string) (bool, error) {
	srcClean, err := cleanP115Path(src)
	if err != nil {
		return false, fmt.Errorf("p115: 源路径无效: %w", err)
	}
	dstClean, err := cleanP115Path(dst)
	if err != nil {
		return false, fmt.Errorf("p115: 目标路径无效: %w", err)
	}
	cookie, err := m.resolveCookie(ctx)
	if err != nil {
		return false, err
	}

	// 1) 逐级解析/创建目标父目录
	dstDir, dstName := splitP115Path(dstClean)
	dstParentCID, err := m.ensureDir(ctx, cookie, dstDir)
	if err != nil {
		return false, err
	}

	// 2) 幂等：目标目录里已存在同名条目 → skipped
	dstEntries, err := m.listDir(ctx, cookie, dstParentCID)
	if err != nil {
		return false, err
	}
	for _, e := range dstEntries {
		if e.Name == dstName {
			return true, nil
		}
	}

	// 3) 解析源路径
	srcDir, srcName := splitP115Path(srcClean)
	srcParentCID, found, err := m.findDir(ctx, cookie, srcDir)
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("p115: 源路径不存在: %s", srcClean)
	}
	srcEntries, err := m.listDir(ctx, cookie, srcParentCID)
	if err != nil {
		return false, err
	}
	var mainEntry *p115ListEntry
	for i := range srcEntries {
		if srcEntries[i].Name == srcName {
			mainEntry = &srcEntries[i]
			break
		}
	}
	if mainEntry == nil {
		return false, fmt.Errorf("p115: 源路径不存在: %s", srcClean)
	}

	// 4) 组装 move 表单
	form := url.Values{}
	form.Set("pid", dstParentCID)
	if mainEntry.IsDir {
		form.Set("cid[0]", mainEntry.ID)
	} else {
		form.Set("fid[0]", mainEntry.ID)
		idx := 1
		for _, e := range collectSidecars(srcEntries, *mainEntry) {
			form.Set(fmt.Sprintf("fid[%d]", idx), e.ID)
			idx++
		}
	}

	// 5) 发 move 请求
	if err := m.move(ctx, cookie, form); err != nil {
		return false, err
	}
	return false, nil
}

func (m *P115Mover) resolveCookie(ctx context.Context) (string, error) {
	var c string
	if m.cookies != nil {
		v, err := m.cookies(ctx)
		if err != nil {
			return "", fmt.Errorf("p115: 获取 cookie 失败: %w", err)
		}
		c = v
	} else {
		c = m.cookie
	}
	c = strings.TrimSpace(c)
	if c == "" {
		return "", errors.New("p115: 115 cookie 未配置")
	}
	return c, nil
}

func cleanP115Path(p string) (string, error) {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "" || p == "." {
		return "", errors.New("路径为空")
	}
	return p, nil
}

func splitP115Path(p string) (dir, name string) {
	dir = path.Dir(p)
	if dir == "." || dir == "/" {
		dir = ""
	}
	name = path.Base(p)
	return dir, name
}

// ensureDir 逐级解析 dst 父目录，不存在则创建；返回最终 cid（根为 "0"）。
func (m *P115Mover) ensureDir(ctx context.Context, cookie, dir string) (string, error) {
	cid := "0"
	if dir == "" || dir == "." {
		return cid, nil
	}
	for _, seg := range strings.Split(dir, "/") {
		if seg == "" {
			continue
		}
		entries, err := m.listDir(ctx, cookie, cid)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				found = e.ID
				break
			}
		}
		if found != "" {
			cid = found
			continue
		}
		// 创建目录
		form := url.Values{}
		form.Set("pid", cid)
		form.Set("cname", seg)
		if err := m.addDir(ctx, cookie, form); err != nil {
			return "", err
		}
		// 建完再列一次父目录取 cid
		after, err := m.listDir(ctx, cookie, cid)
		if err != nil {
			return "", err
		}
		for _, e := range after {
			if e.IsDir && e.Name == seg {
				found = e.ID
				break
			}
		}
		if found == "" {
			return "", fmt.Errorf("p115: 创建目录后未找到目录 %q", seg)
		}
		cid = found
	}
	return cid, nil
}

// findDir 只读解析 dir 路径；任一不存在返回 found=false。
func (m *P115Mover) findDir(ctx context.Context, cookie, dir string) (cid string, found bool, err error) {
	cid = "0"
	if dir == "" || dir == "." {
		return cid, true, nil
	}
	for _, seg := range strings.Split(dir, "/") {
		if seg == "" {
			continue
		}
		entries, err := m.listDir(ctx, cookie, cid)
		if err != nil {
			return "", false, err
		}
		next := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				next = e.ID
				break
			}
		}
		if next == "" {
			return "", false, nil
		}
		cid = next
	}
	return cid, true, nil
}

func (m *P115Mover) listDir(ctx context.Context, cookie, cid string) ([]p115ListEntry, error) {
	if cid == "" {
		cid = "0"
	}
	q := url.Values{
		"aid":      {"1"},
		"cid":      {cid},
		"show_dir": {"1"},
		"limit":    {"1000"},
		"offset":   {"0"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/files?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("p115: 构造列目录请求失败: %w", err)
	}
	m.setHeaders(req, cookie)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("p115: 列目录请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("p115: 读取列目录响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("p115: 列目录 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	var env struct {
		State bool            `json:"state"`
		Error string          `json:"error"`
		Errno json.RawMessage `json:"errno"`
		Code  json.RawMessage `json:"code"`
		Data  []struct {
			FID   flexString      `json:"fid"`
			CID   flexString      `json:"cid"`
			PID   flexString      `json:"pid"`
			Name  string          `json:"n"`
			Size  flexString      `json:"s"`
			IsDir json.RawMessage `json:"is_dir"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("p115: 列目录响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		return nil, p115APIError("列目录", env.Error, env.Errno, env.Code, body)
	}
	out := make([]p115ListEntry, 0, len(env.Data))
	for _, d := range env.Data {
		e := p115ListEntry{ID: string(d.FID), Name: d.Name}
		if string(d.CID) != "" && string(d.CID) != string(d.PID) && (string(d.FID) == "" || string(d.FID) == "0") {
			e.IsDir = true
			e.ID = string(d.CID)
		}
		if raw := strings.TrimSpace(string(d.IsDir)); raw == "true" || raw == "1" || raw == "\"1\"" {
			e.IsDir = true
		}
		if e.IsDir && string(d.CID) != "" {
			e.ID = string(d.CID)
		}
		if d.Size != "" {
			if v, err := strconv.ParseInt(string(d.Size), 10, 64); err == nil {
				e.Size = v
			}
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *P115Mover) addDir(ctx context.Context, cookie string, form url.Values) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/files/add", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("p115: 构造建目录请求失败: %w", err)
	}
	m.setHeaders(req, cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("p115: 建目录请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("p115: 读取建目录响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("p115: 建目录 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	env, err := parseP115Envelope(body)
	if err != nil {
		return fmt.Errorf("p115: 建目录响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		return env.err("建目录")
	}
	return nil
}

func (m *P115Mover) move(ctx context.Context, cookie string, form url.Values) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/files/move", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("p115: 构造移动请求失败: %w", err)
	}
	m.setHeaders(req, cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("p115: 移动请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("p115: 读取移动响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("p115: 移动 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	env, err := parseP115Envelope(body)
	if err != nil {
		return fmt.Errorf("p115: 移动响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		return env.err("移动")
	}
	return nil
}

func (m *P115Mover) setHeaders(req *http.Request, cookie string) {
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", p115ChromeUA)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
}

type p115Envelope struct {
	State bool            `json:"state"`
	Error string          `json:"error"`
	Errno json.RawMessage `json:"errno"`
	Code  json.RawMessage `json:"code"`
	body  []byte
}

func parseP115Envelope(body []byte) (p115Envelope, error) {
	var env p115Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return env, err
	}
	env.body = body
	return env, nil
}

func (e p115Envelope) err(op string) error {
	return p115APIError(op, e.Error, e.Errno, e.Code, e.body)
}

func p115APIError(op, msg string, errno, code json.RawMessage, body []byte) error {
	rawErrno := strings.TrimSpace(string(errno))
	rawCode := strings.TrimSpace(string(code))
	codeVal := rawCode
	if rawCode == "" || rawCode == "null" || rawCode == "0" || rawCode == "\"0\"" {
		codeVal = rawErrno
	}
	if msg == "" {
		msg = truncateText(string(body), 200)
	}
	return fmt.Errorf("p115: %s失败 errno=%s error=%q", op, strings.Trim(codeVal, "\""), msg)
}

func collectSidecars(entries []p115ListEntry, main p115ListEntry) []p115ListEntry {
	ext := path.Ext(main.Name)
	stem := strings.TrimSuffix(main.Name, ext)
	prefix := stem + "."
	var out []p115ListEntry
	for _, e := range entries {
		if e.IsDir || e.Name == main.Name {
			continue
		}
		if !strings.HasPrefix(e.Name, prefix) {
			continue
		}
		sideExt := strings.ToLower(path.Ext(e.Name))
		if !p115SidecarExts[sideExt] {
			continue
		}
		out = append(out, e)
	}
	return out
}
