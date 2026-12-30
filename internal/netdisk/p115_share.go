package netdisk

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

// ShareLink 是 115 分享链接的解析结果（M-2 分享详情 / 转存用）。
type ShareLink struct {
	ShareCode   string // 分享码：链接 /s/<code> 段（如 sw3abc123）
	ReceiveCode string // 提取码：?password= / ?pwd= 或文本「提取码: xxxx」
	Raw         string // 原始输入
}

// ParseP115Share 从分享链接（或带提取码的文本）里解析分享码与提取码。
// 支持的形态：
//   - https://115.com/s/sw3abc?password=abcd
//   - https://115cdn.com/s/sw3abc （无提取码）
//   - https://115.com/s/sw3abc#  （带 fragment）
//   - 文本里附「提取码: abcd」/「提取码：abcd」
//
// 非 115 分享链接返回 error（不做兜底猜测）。
func ParseP115Share(raw string) (ShareLink, error) {
	out := ShareLink{Raw: strings.TrimSpace(raw)}
	text := out.Raw
	if text == "" {
		return out, errors.New("netdisk: 分享链接为空")
	}
	// 文本里的「提取码」
	if idx := strings.LastIndex(text, "提取码"); idx >= 0 {
		rest := strings.TrimLeft(text[idx+len("提取码"):], ":： \t")
		if f := strings.Fields(rest); len(f) > 0 {
			out.ReceiveCode = strings.Trim(f[0], "，,。;；()（）")
		}
		text = strings.TrimSpace(text[:idx])
	}
	if !strings.HasPrefix(strings.ToLower(text), "http") {
		// 链接可能夹在文本里（如「看看这个 https://115.com/s/xxx …」）：取第一个 http(s) token。
		fields := strings.Fields(text)
		found := ""
		for _, f := range fields {
			if strings.HasPrefix(strings.ToLower(f), "http") {
				found = f
				break
			}
		}
		if found == "" {
			return out, errors.New("netdisk: 分享链接格式不合法")
		}
		text = found
	}
	u, err := url.Parse(text)
	if err != nil || u.Host == "" {
		return out, errors.New("netdisk: 分享链接格式不合法")
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	if host != "115.com" && host != "115cdn.com" && host != "anxia.com" {
		return out, errors.New("netdisk: 不是 115 分享链接")
	}
	q := u.Query()
	for _, k := range []string{"password", "pwd", "passcode", "extractcode"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" && out.ReceiveCode == "" {
			out.ReceiveCode = v
		}
	}
	// /s/<code> 段（大小写敏感）
	p := strings.Trim(u.Path, "/")
	if i := strings.Index(p, "s/"); i >= 0 {
		out.ShareCode = strings.TrimSpace(p[i+2:])
	}
	if out.ShareCode == "" {
		return out, errors.New("netdisk: 分享链接里找不到分享码")
	}
	return out, nil
}

// ShareEntry 是 115 分享列表里的一项（M-2）。
type ShareEntry struct {
	// ID 是可直接下发给 share/receive、rb/delete 的归一化 ID：
	// 目录取 cid（目录项自身 ID），文件取 fid。
	ID    string
	Name  string
	Size  int64
	IsDir bool
	// ParentCID 是该项所在目录（分享内）；根为 "0"。
	ParentCID string
}

// 115 业务错误码（M-2 实测/社区确认）。
const (
	P115ErrnoDeleteWarn   = 800007 // 删除警告：补 ignore_warn=1 重试一次
	P115ErrnoReceiveBusy  = 990007 // 文件夹中有正在执行的接收或上传任务：等待后重试（2026-12-29 转存实测：转存是异步任务，刚转存完立刻删会撞上）
	P115ErrnoPrevTaskBusy = 990009 // 上一个任务未完成：等待后重试
	P115ErrnoNoSpace      = 300001 // 空间不足
)

// shareListLimit 是分享列表每页条数（分页用，110 左右以减少翻页次数，降低风控暴露）。
const shareListLimit = 110

// shareEnvelope 是 share/* 与 rb/* 接口的宽容响应外壳（state/errno/error 形态不统一）。
type shareEnvelope struct {
	State bool            `json:"state"`
	Error string          `json:"error"`
	Errno json.RawMessage `json:"errno"`
	Code  json.RawMessage `json:"code"`
	Msg   string          `json:"msg"`
	Data  struct {
		List  []json.RawMessage `json:"list"`
		Count json.RawMessage   `json:"count"`
	} `json:"data"`
}

// flexString 解析 JSON 字符串或数字为字符串。
// 115 的 share/snap 条目里 fid/cid/pid 的数字/字符串形态不统一：
// 实测（2026-12-30）分享根下的文件项为 "cid":0（数字）、目录项为 "cid":"3595..."（字符串）；
// 用 string 直接解析会让整个条目 Unmarshal 失败并被静默跳过。
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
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

// rawErrno 把 errno/code 字段（可能是 ""、数字、字符串）解析成 int。
func rawErrno(raw json.RawMessage) int {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// shareErr 把响应外壳转成错误（nil 表示成功）。
func (env shareEnvelope) err() error {
	if code := rawErrno(env.Errno); code != 0 {
		msg := env.Error
		if msg == "" {
			msg = env.Msg
		}
		return &ErrP115API{Code: code, Msg: msg}
	}
	if code := rawErrno(env.Code); code != 0 {
		return &ErrP115API{Code: code, Msg: env.Error}
	}
	if !env.State {
		msg := env.Error
		if msg == "" {
			msg = env.Msg
		}
		if msg == "" {
			msg = "接口返回 state=false"
		}
		return &ErrP115API{Code: 0, Msg: msg}
	}
	return nil
}

// setShareHeaders 给分享/回收站接口设置请求头（115 带 Cookie 的 webapi 请求必须带 X-Requested-With）。
func (p *P115) setShareHeaders(req *http.Request, cookie, ua string) {
	p.setWebHeaders(req, cookie, ua)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", "https://115.com")
}

// ShareSnap 取分享内某目录的一页清单（GET /share/snap，M-2）。
// cid 为空或 "0" 表示分享根目录；返回本页条目与被归一化的 cid。
func (p *P115) ShareSnap(ctx context.Context, cookie string, link ShareLink, cid string, offset, limit int) ([]ShareEntry, error) {
	if link.ShareCode == "" {
		return nil, errors.New("netdisk: 分享码为空")
	}
	if cid == "" {
		cid = "0"
	}
	if limit <= 0 {
		limit = shareListLimit
	}
	q := url.Values{
		"share_code":   {link.ShareCode},
		"receive_code": {link.ReceiveCode},
		"cid":          {cid},
		"offset":       {strconv.Itoa(offset)},
		"limit":        {strconv.Itoa(limit)},
		"format":       {"json"},
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p.webBase()+"/share/snap?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	p.setShareHeaders(req, cookie, "")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 分享详情请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("netdisk: 分享详情 HTTP %d", resp.StatusCode)
	}
	var env shareEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: 分享详情响应解析失败: %w", err)
	}
	if err := env.err(); err != nil {
		return nil, err
	}
	out := make([]ShareEntry, 0, len(env.Data.List))
	for _, item := range env.Data.List {
		var d struct {
			FID   flexString      `json:"fid"`
			CID   flexString      `json:"cid"`
			PID   flexString      `json:"pid"`
			Name  string          `json:"n"`
			Size  json.Number     `json:"s"`
			Pick  flexString      `json:"pc"`
			FC    json.RawMessage `json:"fc"`
			IsDir json.RawMessage `json:"is_dir"`
		}
		if err := json.Unmarshal(item, &d); err != nil {
			continue
		}
		dir := false
		if raw := strings.Trim(string(d.IsDir), `"`); raw == "true" || raw == "1" {
			dir = true
		}
		// 仅在 fc 字段确实存在且为 0 时按目录判定（空/缺省不能默认成目录）。
		if fc := strings.Trim(strings.TrimSpace(string(d.FC)), `"`); fc != "" && fc != "null" && rawErrno(d.FC) == 0 {
			dir = true
		}
		fid, dcid, pid := string(d.FID), string(d.CID), string(d.PID)
		if !dir && (fid == "" || fid == "0") && dcid != "" {
			dir = true
		}
		id := fid
		if dir && dcid != "" {
			id = dcid
		}
		parent := pid
		if parent == "" {
			// 文件项的 cid 是父目录；目录项用请求 cid 兜底。
			if dir {
				parent = cid
			} else {
				parent = dcid
			}
		}
		e := ShareEntry{ID: id, Name: d.Name, IsDir: dir, ParentCID: parent}
		if d.Size != "" {
			if v, err := d.Size.Int64(); err == nil {
				e.Size = v
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// ShareListAll 翻页取分享内某目录的全部条目（终止条件：本页条数 < limit）。
func (p *P115) ShareListAll(ctx context.Context, cookie string, link ShareLink, cid string) ([]ShareEntry, error) {
	var all []ShareEntry
	for offset, pages := 0, 0; pages < 50; pages++ {
		page, err := p.ShareSnap(ctx, cookie, link, cid, offset, shareListLimit)
		if err != nil {
			return all, err
		}
		all = append(all, page...)
		if len(page) < shareListLimit {
			break
		}
		offset += len(page)
	}
	return all, nil
}

// p115BusyRetryDelay 是 990009 重试前的等待（测试可改小）。
var p115BusyRetryDelay = 2 * time.Second

// p115WithBusyRetry 对「上一个任务未完成/文件夹中有正在执行的接收或上传任务」
// （990009 / 990007）做有限次等待重试；延迟按 p115BusyRetryDelay 递增（1x/5x/15x/30x），
// 转存大目录的服务端接收任务实测可能要 1–2 分钟才结束（2026-12-29 --write-share 实测）。
func p115WithBusyRetry(ctx context.Context, tries int, fn func() error) error {
	if tries <= 0 {
		tries = 1
	}
	mults := []int64{1, 5, 15, 30}
	var err error
	for i := 0; i < tries; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if !isBusyErr(err) {
			return err
		}
		m := mults[i]
		if i >= len(mults) {
			m = mults[len(mults)-1]
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p115BusyRetryDelay * time.Duration(m)):
		}
	}
	return err
}

func isBusyErr(err error) bool {
	var api *ErrP115API
	if errors.As(err, &api) && (api.Code == P115ErrnoPrevTaskBusy || api.Code == P115ErrnoReceiveBusy) {
		return true
	}
	return false
}

// ShareReceive 把分享里的一个文件/目录转存到目标目录 cid（POST /share/receive，M-2 写操作）。
// fileID 是分享内的归一化 ID（目录取 cid，文件取 fid）；targetCID 是本账号网盘里的目标目录（"0" 为根）。
func (p *P115) ShareReceive(ctx context.Context, cookie string, link ShareLink, fileID, targetCID string) error {
	if link.ShareCode == "" || fileID == "" {
		return errors.New("netdisk: 转存参数缺失（share_code / file_id）")
	}
	if targetCID == "" {
		targetCID = "0"
	}
	return p115WithBusyRetry(ctx, 2, func() error {
		form := url.Values{
			"share_code":   {link.ShareCode},
			"receive_code": {link.ReceiveCode},
			"file_id":      {fileID},
			"cid":          {targetCID},
		}
		req, err := http.NewRequestWithContext(ctx, "POST", p.webBase()+"/share/receive",
			strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		p.setShareHeaders(req, cookie, "")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := p.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("netdisk: 转存请求失败: %w", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode != 200 {
			return fmt.Errorf("netdisk: 转存 HTTP %d", resp.StatusCode)
		}
		var env shareEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			return fmt.Errorf("netdisk: 转存响应解析失败: %w", err)
		}
		return env.err()
	})
}

// Mkdir 在父目录 pid 下新建目录（POST /files/add），返回新目录 cid。
func (p *P115) Mkdir(ctx context.Context, cookie, pid, name string) (string, error) {
	if name == "" {
		return "", errors.New("netdisk: 目录名为空")
	}
	if pid == "" {
		pid = "0"
	}
	form := url.Values{"pid": {pid}, "cname": {name}}
	req, err := http.NewRequestWithContext(ctx, "POST", p.webBase()+"/files/add",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	p.setShareHeaders(req, cookie, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("netdisk: 新建目录请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("netdisk: 新建目录 HTTP %d", resp.StatusCode)
	}
	var out struct {
		State bool            `json:"state"`
		Error string          `json:"error"`
		Errno json.RawMessage `json:"errno"`
		Code  json.RawMessage `json:"code"`
		Msg   string          `json:"msg"`
		CID   json.RawMessage `json:"cid"`
		CName string          `json:"cname"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("netdisk: 新建目录响应解析失败: %w", err)
	}
	// 20004 = 已存在同名目录（某些路径会返回）
	if !out.State && rawErrno(out.Errno) == 20004 || rawErrno(out.Code) == 20004 {
		return "", &ErrP115API{Code: 20004, Msg: "目录已存在"}
	}
	if err := (shareEnvelope{State: out.State, Error: out.Error, Errno: out.Errno, Code: out.Code, Msg: out.Msg}).err(); err != nil {
		return "", err
	}
	return strings.Trim(strings.TrimSpace(string(out.CID)), `"`), nil
}

// EnsureDir 逐级确保网盘目录路径存在（缺则建），返回目标目录 cid。
func (p *P115) EnsureDir(ctx context.Context, cookie, dir string) (string, error) {
	clean := strings.Trim(strings.Trim(path.Clean("/"+strings.TrimSpace(dir)), "/"), "/")
	if clean == "" || clean == "." {
		return "0", nil
	}
	cid := "0"
	for _, name := range strings.Split(clean, "/") {
		entries, err := p.ListDir(ctx, cookie, cid)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.IsDir && e.Name == name {
				found = e.ID
				break
			}
		}
		if found != "" {
			cid = found
			continue
		}
		newCID, err := p.Mkdir(ctx, cookie, cid, name)
		if err != nil {
			// 已存在（并发/重试）→ 重列一次兜底。
			var api *ErrP115API
			if errors.As(err, &api) && api.Code == 20004 {
				entries, lerr := p.ListDir(ctx, cookie, cid)
				if lerr == nil {
					for _, e := range entries {
						if e.IsDir && e.Name == name {
							found = e.ID
							break
						}
					}
				}
				if found != "" {
					cid = found
					continue
				}
			}
			return "", err
		}
		if newCID == "" {
			// 响应未给 cid：重列一次找刚建的目录。
			entries, lerr := p.ListDir(ctx, cookie, cid)
			if lerr == nil {
				for _, e := range entries {
					if e.IsDir && e.Name == name {
						newCID = e.ID
						break
					}
				}
			}
		}
		if newCID == "" {
			return "", fmt.Errorf("netdisk: 新建目录后找不到 %s", name)
		}
		cid = newCID
	}
	return cid, nil
}

// DeleteFiles 把文件/目录移入回收站（POST /rb/delete，M-2 写操作）。
// pid 是父目录 ID（根目录 "0"）；115 文档标为必填，总是带上以兼容服务端校验。
// 遇到 800007（删除警告）自动补 ignore_warn=1 再试一次；
// 遇到 990007/990009（接收/上传任务未完）递增等待重试——刚转存完就删是常态（转存异步任务 1–2 分钟）。
func (p *P115) DeleteFiles(ctx context.Context, cookie, pid string, fids []string) error {
	if len(fids) == 0 {
		return errors.New("netdisk: 删除参数缺失（fids）")
	}
	if pid == "" {
		pid = "0"
	}
	return p115WithBusyRetry(ctx, 5, func() error {
		form := url.Values{"pid": {pid}}
		for i, fid := range fids {
			form.Set(fmt.Sprintf("fid[%d]", i), fid)
		}
		return p.sendDelete(ctx, cookie, form)
	})
}

func (p *P115) sendDelete(ctx context.Context, cookie string, form url.Values) error {
	do := func(v url.Values) (shareEnvelope, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", p.webBase()+"/rb/delete",
			strings.NewReader(v.Encode()))
		if err != nil {
			return shareEnvelope{}, err
		}
		p.setShareHeaders(req, cookie, "")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := p.HTTP.Do(req)
		if err != nil {
			return shareEnvelope{}, fmt.Errorf("netdisk: 删除请求失败: %w", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode != 200 {
			return shareEnvelope{}, fmt.Errorf("netdisk: 删除 HTTP %d", resp.StatusCode)
		}
		var env shareEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			return shareEnvelope{}, fmt.Errorf("netdisk: 删除响应解析失败: %w", err)
		}
		return env, nil
	}
	env, err := do(form)
	if err != nil {
		return err
	}
	if err := env.err(); err != nil {
		var api *ErrP115API
		if errors.As(err, &api) && api.Code == P115ErrnoDeleteWarn {
			// 删除警告：补 ignore_warn=1 再试一次。
			form.Set("ignore_warn", "1")
			env2, err2 := do(form)
			if err2 != nil {
				return err2
			}
			return env2.err()
		}
		return err
	}
	return nil
}
