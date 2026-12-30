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

// 115 风控相关哨兵错误（errors.Is 可用）。
var (
	ErrP115Cooling     = errors.New("p115: 账号风控冷却中，跳过本轮")
	ErrP115RateLimited = errors.New("p115: 触发风控")
)

// P115RateLimitError 是命中 115 风控特征的错误（HTTP 状态码 / 响应体业务码或文案）。
type P115RateLimitError struct {
	Op     string
	Status int
	Body   string
}

func (e *P115RateLimitError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("p115: %s触发风控 HTTP %d body=%q", e.Op, e.Status, e.Body)
	}
	return fmt.Sprintf("p115: %s触发风控 body=%q", e.Op, e.Body)
}

func (e *P115RateLimitError) Unwrap() error { return ErrP115RateLimited }

// P115MoverConfig 是 115 移动适配器配置（BR-3 真实 Mover 实现）。
type P115MoverConfig struct {
	Cookie      string                                    // 115 web cookie（形如 "UID=...; CID=...; SEID=..."）
	Cookies     func(ctx context.Context) (string, error) // 可选动态取 cookie，优先于 Cookie
	BaseURL     string                                    // 默认 "https://webapi.115.com"
	Client      *http.Client
	MinReadGap  time.Duration                                    // 只读请求最小间隔，默认 1s（≤1 req/s）
	MinWriteGap time.Duration                                    // 写操作最小间隔，默认 3s（相邻写 ≥3s）
	Jitter      float64                                          // 间隔抖动比例 0..0.5，默认 0.5
	Now         func() time.Time                                 // 默认 time.Now（测试注入）
	Sleep       func(ctx context.Context, d time.Duration) error // 默认 ctx-aware sleep（测试注入）
	InboxDir    string                                           // 待整理目录名（相对 115 根），默认 "待整理"
	InboxCID    string                                           // 待整理目录 cid（非空且 != "0" 时直接按 cid 解析）
	LibraryDir  string                                           // 媒体库根目录名（相对 115 根）；空 = 从 115 根解析 targetDir（行为不变）
	LibraryCID  string                                           // 媒体库根目录 cid（非空且 != "0" 时优先于 LibraryDir；targetDir 相对库根解析）
	Blocked     func(ctx context.Context) bool                   // 账号冷却中 → 不发请求，直接返回 ErrP115Cooling
	OnRateLimit func(ctx context.Context, err error)             // 命中风控特征时回调（由上层写 account_cooldown）
	Pacer       *Pacer                                           // 可选共享节流器（server 侧与目录浏览 API 共用同一实例）；nil 则按 MinReadGap/MinWriteGap/Jitter 新建
}

// P115Mover 通过 115 webapi 实现 organize.Mover（同盘移动 + 逐级建目录）。
type P115Mover struct {
	cookie  string
	cookies func(ctx context.Context) (string, error)
	baseURL string
	client  *http.Client

	inboxDir    string
	inboxCID    string
	libraryDir  string
	libraryCID  string
	blocked     func(ctx context.Context) bool
	onRateLimit func(ctx context.Context, err error)

	pacer *Pacer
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
	inboxDir := strings.TrimSpace(cfg.InboxDir)
	if inboxDir == "" {
		inboxDir = "待整理"
	}
	if clean, err := cleanP115Path(inboxDir); err == nil {
		inboxDir = clean
	}
	pacer := cfg.Pacer
	if pacer == nil {
		pacer = NewPacer(PacerConfig{MinReadGap: cfg.MinReadGap, MinWriteGap: cfg.MinWriteGap, Jitter: cfg.Jitter, Now: cfg.Now, Sleep: cfg.Sleep})
	}
	return &P115Mover{
		cookie:      strings.TrimSpace(cfg.Cookie),
		cookies:     cfg.Cookies,
		baseURL:     base,
		client:      client,
		inboxDir:    inboxDir,
		inboxCID:    strings.TrimSpace(cfg.InboxCID),
		libraryDir:  strings.TrimSpace(cfg.LibraryDir),
		libraryCID:  strings.TrimSpace(cfg.LibraryCID),
		blocked:     cfg.Blocked,
		onRateLimit: cfg.OnRateLimit,
		pacer:       pacer,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// wait 在发请求前按读/写类别等待最小间隔 + 抖动（首请求不等待）。
// 节流逻辑在 Pacer（见 p115_pace.go）：P115Mover 与 /netdisk 目录浏览 API 共用同一实例。
func (m *P115Mover) wait(ctx context.Context, write bool) error {
	return m.pacer.Wait(ctx, write)
}

func (m *P115Mover) checkBlocked(ctx context.Context) error {
	if m.blocked != nil && m.blocked(ctx) {
		return ErrP115Cooling
	}
	return nil
}

func (m *P115Mover) notifyRateLimit(ctx context.Context, err error) {
	if m.onRateLimit != nil {
		m.onRateLimit(ctx, err)
	}
}

func isP115RateLimit(status int, body string) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusMethodNotAllowed, http.StatusTeapot:
		return true
	}
	for _, needle := range []string{"590075", "770004", "911", "频繁", "稍后再试", "风控"} {
		if strings.Contains(body, needle) {
			return true
		}
	}
	return false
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
	ID       string // 文件 fid 或目录 cid（目录条目取 JSON 的 cid 字段）
	CID      string // 原始 JSON cid 字段（目录条目即该目录 cid；文件条目为所在目录 cid）
	Name     string
	PickCode string // 115 pickcode（文件条目的取直链标识）
	IsDir    bool
	Size     int64
}

// Move 把 115 根目录 (aid=1) 下的 src slash 路径移动到 dst。
// 幂等：目标路径已存在则 skipped=true, nil 且不发 move。
func (m *P115Mover) Move(ctx context.Context, src, dst string) (bool, error) {
	if err := m.checkBlocked(ctx); err != nil {
		return false, err
	}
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

	// 1) 解析媒体库根（配置了 LibraryCID/LibraryDir 时，targetDir 相对库根解析；否则从 115 根）
	rootCID, err := m.libraryRootCID(ctx, cookie)
	if err != nil {
		return false, err
	}
	// 2) 逐级解析/创建目标父目录
	dstDir, dstName := splitP115Path(dstClean)
	dstParentCID, err := m.ensureDirFrom(ctx, cookie, rootCID, dstDir)
	if err != nil {
		return false, err
	}

	// 3) 幂等：目标目录里已存在同名条目 → skipped
	dstEntries, err := m.listDir(ctx, cookie, dstParentCID)
	if err != nil {
		return false, err
	}
	for _, e := range dstEntries {
		if e.Name == dstName {
			return true, nil
		}
	}

	// 4) 解析源路径（待整理目录已配置 cid 时从 inboxCID 起步逐段下钻，避免从根逐级 findDir）
	srcDir, srcName := splitP115Path(srcClean)
	srcParentCID, found, err := m.resolveSrcParentCID(ctx, cookie, srcDir)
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

	// 5) 组装 move 表单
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

	// 6) 发 move 请求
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

// ensureDir 逐级解析 dst 父目录（从 115 根开始），不存在则创建；返回最终 cid（根为 "0"）。
func (m *P115Mover) ensureDir(ctx context.Context, cookie, dir string) (string, error) {
	return m.ensureDirFrom(ctx, cookie, "0", dir)
}

// libraryRootCID 解析媒体库根 cid：LibraryCID 直接生效；否则按 LibraryDir 从根只读解析（不存在报错）；都未配置则返回 "0"。
func (m *P115Mover) libraryRootCID(ctx context.Context, cookie string) (string, error) {
	if m.libraryCID != "" && m.libraryCID != "0" {
		return m.libraryCID, nil
	}
	if m.libraryDir != "" {
		cid, found, err := m.findDir(ctx, cookie, m.libraryDir)
		if err != nil {
			return "", err
		}
		if !found {
			return "", fmt.Errorf("p115: 媒体库根目录不存在: %s", m.libraryDir)
		}
		return cid, nil
	}
	return "0", nil
}

// ensureDirFrom 从 startCID 开始逐级解析 dir，不存在则创建；返回最终 cid（startCID 为空视为 "0"）。
func (m *P115Mover) ensureDirFrom(ctx context.Context, cookie, startCID, dir string) (string, error) {
	cid := startCID
	if cid == "" {
		cid = "0"
	}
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

// resolveSrcParentCID 解析源文件所在父目录 cid。
// InboxCID 非空且 != "0"，且 srcDir 等于 inboxDir 或位于其下（前缀 inboxDir + "/"）时，
// 从 inboxCID 起步逐段用 listByCID 按目录名下钻；否则回退 findDir 从 115 根解析。
func (m *P115Mover) resolveSrcParentCID(ctx context.Context, cookie, srcDir string) (cid string, found bool, err error) {
	if m.inboxCID != "" && m.inboxCID != "0" &&
		(srcDir == m.inboxDir || strings.HasPrefix(srcDir, m.inboxDir+"/")) {
		rel := strings.TrimPrefix(srcDir, m.inboxDir)
		rel = strings.TrimPrefix(rel, "/")
		cid = m.inboxCID
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" {
				continue
			}
			entries, err := m.listByCID(ctx, cid)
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
	return m.findDir(ctx, cookie, srcDir)
}

// listByCID 是无 cookie 参数的内部列目录入口（先 resolveCookie 再节流再发请求），供 P115Lister 复用。
func (m *P115Mover) listByCID(ctx context.Context, cid string) ([]p115ListEntry, error) {
	cookie, err := m.resolveCookie(ctx)
	if err != nil {
		return nil, err
	}
	return m.listDir(ctx, cookie, cid)
}

func (m *P115Mover) listDir(ctx context.Context, cookie, cid string) ([]p115ListEntry, error) {
	if err := m.wait(ctx, false); err != nil {
		return nil, err
	}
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
		if isP115RateLimit(resp.StatusCode, string(body)) {
			rl := &P115RateLimitError{Op: "列目录", Status: resp.StatusCode, Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return nil, rl
		}
		return nil, fmt.Errorf("p115: 列目录 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	var env struct {
		State bool            `json:"state"`
		Error string          `json:"error"`
		Errno json.RawMessage `json:"errno"`
		Code  json.RawMessage `json:"code"`
		Data  []struct {
			FID      flexString      `json:"fid"`
			CID      flexString      `json:"cid"`
			PID      flexString      `json:"pid"`
			Name     string          `json:"n"`
			PickCode string          `json:"pc"`
			Size     flexString      `json:"s"`
			IsDir    json.RawMessage `json:"is_dir"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("p115: 列目录响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		if isP115RateLimit(0, string(body)) {
			rl := &P115RateLimitError{Op: "列目录", Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return nil, rl
		}
		return nil, p115APIError("列目录", env.Error, env.Errno, env.Code, body)
	}
	out := make([]p115ListEntry, 0, len(env.Data))
	for _, d := range env.Data {
		e := p115ListEntry{ID: string(d.FID), CID: string(d.CID), Name: d.Name, PickCode: d.PickCode}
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
	if err := m.wait(ctx, true); err != nil {
		return err
	}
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
		if isP115RateLimit(resp.StatusCode, string(body)) {
			rl := &P115RateLimitError{Op: "建目录", Status: resp.StatusCode, Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return rl
		}
		return fmt.Errorf("p115: 建目录 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	env, err := parseP115Envelope(body)
	if err != nil {
		return fmt.Errorf("p115: 建目录响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		if isP115RateLimit(0, string(body)) {
			rl := &P115RateLimitError{Op: "建目录", Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return rl
		}
		return env.err("建目录")
	}
	return nil
}

func (m *P115Mover) move(ctx context.Context, cookie string, form url.Values) error {
	if err := m.wait(ctx, true); err != nil {
		return err
	}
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
		if isP115RateLimit(resp.StatusCode, string(body)) {
			rl := &P115RateLimitError{Op: "移动", Status: resp.StatusCode, Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return rl
		}
		return fmt.Errorf("p115: 移动 HTTP %d body=%q", resp.StatusCode, truncateText(string(body), 200))
	}
	env, err := parseP115Envelope(body)
	if err != nil {
		return fmt.Errorf("p115: 移动响应解析失败: %w body=%q", err, truncateText(string(body), 200))
	}
	if !env.State {
		if isP115RateLimit(0, string(body)) {
			rl := &P115RateLimitError{Op: "移动", Body: truncateText(string(body), 200)}
			m.notifyRateLimit(ctx, rl)
			return rl
		}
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

// MoveFromLibraryToInbox 把媒体库根（LibraryCID）下 srcDir 目录里名为 candidates 之一（按序取第一个存在的）
// 的文件移回待整理目录（InboxCID）下的 dst（相对 inbox 路径）。仅用于误整理回滚。
func (m *P115Mover) MoveFromLibraryToInbox(ctx context.Context, srcDir, dst string, candidates []string) (bool, error) {
	if err := m.checkBlocked(ctx); err != nil {
		return false, err
	}
	dstClean, err := cleanP115Path(dst)
	if err != nil {
		return false, fmt.Errorf("p115: 目标路径无效: %w", err)
	}
	cookie, err := m.resolveCookie(ctx)
	if err != nil {
		return false, err
	}
	rootCID, err := m.libraryRootCID(ctx, cookie)
	if err != nil {
		return false, err
	}
	srcParentCID := rootCID
	cleanDir := strings.Trim(strings.ReplaceAll(strings.TrimSpace(srcDir), "\\", "/"), "/")
	for _, seg := range strings.Split(cleanDir, "/") {
		if seg == "" {
			continue
		}
		entries, err := m.listDir(ctx, cookie, srcParentCID)
		if err != nil {
			return false, err
		}
		next := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				next = e.ID
				break
			}
		}
		if next == "" {
			return false, fmt.Errorf("p115: 源目录不存在: %s", cleanDir)
		}
		srcParentCID = next
	}
	srcEntries, err := m.listDir(ctx, cookie, srcParentCID)
	if err != nil {
		return false, err
	}
	var mainEntry *p115ListEntry
	for _, cand := range candidates {
		if strings.TrimSpace(cand) == "" {
			continue
		}
		for i := range srcEntries {
			if srcEntries[i].Name == cand {
				mainEntry = &srcEntries[i]
				break
			}
		}
		if mainEntry != nil {
			break
		}
	}
	if mainEntry == nil {
		return false, fmt.Errorf("p115: 源文件不存在: %s 候选=%v", cleanDir, candidates)
	}
	startCID := m.inboxCID
	if startCID == "" || startCID == "0" {
		return false, errors.New("p115: 待整理目录 cid 未配置")
	}
	dstDir, dstName := splitP115Path(dstClean)
	dstParentCID, err := m.ensureDirFrom(ctx, cookie, startCID, dstDir)
	if err != nil {
		return false, err
	}
	dstEntries, err := m.listDir(ctx, cookie, dstParentCID)
	if err != nil {
		return false, err
	}
	for _, e := range dstEntries {
		if e.Name == dstName {
			return true, nil
		}
	}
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
	if err := m.move(ctx, cookie, form); err != nil {
		return false, err
	}
	return false, nil
}
