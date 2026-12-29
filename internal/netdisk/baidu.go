package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 百度网盘客户端（BR-2 百度落地，2026-12-29）。
//
// 接口面（百度网页版公开接口形态，社区通用口径）：
//   - 提取码校验 POST {Base}/share/verify?surl=<surl>&t=<ms>      form: pwd=          → {errno, randsk}
//   - 分享列表   GET  {Base}/share/list?shorturl=<surl>&root=1    或 dir=<绝对路径>    → {errno, shareid, uk, list:[...]}
//   - 转存       POST {Base}/share/transfer?shareid=&from=&sekey= form: path=&fsidlist= → {errno}
//   - 列目录     GET  {Base}/api/list?dir=<绝对路径>&web=1                            → {errno, list:[...]}
//   - 建目录     POST {Base}/api/create?a=commit&bdstoken=        form: path=&isdir=1  → {errno}
//   - 取直链     POST {Base}/api/download?type=dlink              form: fidlist=[fsid] → {errno, dlink:[...]}
//   - 删除       POST {Base}/api/filemanager?bdstoken=&a=delete    form: filelist=[...] → {errno}
//   - CSRF token GET  {Base}/api/gettemplatevariable?fields=["bdstoken"]           → {errno, result:{bdstoken}}
//
// errno 口径：0=成功、12=目标已存在/部分已转存、105=链接错误、-9=提取码错误、
// -6=未登录（BDUSS 失效）、111=登录态过期、-70=操作频繁、-62=请求过多需滑块。
//
// ⚠️ 边界：以上接口按公开网页版形态实现，单测走 httptest 假服务；**真实接口需绑定
// 百度 Cookie 后实测回填**（同 M-2 / M-3 惯例），Cookie 不得写死或提交进仓库。

// BaiduBase 是百度网盘网页版 API 基址。
const BaiduBase = "https://pan.baidu.com"

// BaiduDefaultUA 是百度网页版浏览器 UA（取直链 / 下载必须带，否则 403）。
const BaiduDefaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// ErrBaiduAPI 是百度接口返回的业务失败（errno != 0）。
type ErrBaiduAPI struct {
	Errno   int
	Message string
	Status  int
}

func (e *ErrBaiduAPI) Error() string {
	return fmt.Sprintf("netdisk: 百度接口失败 errno=%d status=%d msg=%q", e.Errno, e.Status, e.Message)
}

// ErrCode 实现 transfer.apiCoder（业务错误码，供错误分类用）。
func (e *ErrBaiduAPI) ErrCode() int { return e.Errno }

// HTTPStatus 实现 transfer.apiStatuser（HTTP 状态码，供错误分类用）。
func (e *ErrBaiduAPI) HTTPStatus() int { return e.Status }

// BaiduAuthExpired 判断错误是否属于「未登录 / 登录态过期」。
func BaiduAuthExpired(err error) bool {
	var ae *ErrBaiduAPI
	if errors.As(err, &ae) {
		return ae.Errno == -6 || ae.Errno == 111
	}
	return false
}

// Baidu 是百度网盘客户端（cookie 由调用方传入）。
type Baidu struct {
	UA   string
	HTTP *http.Client
	Base string
}

// NewBaidu 构造百度客户端。
func NewBaidu() *Baidu {
	return &Baidu{
		UA:   BaiduDefaultUA,
		HTTP: &http.Client{Timeout: 20 * time.Second},
		Base: BaiduBase,
	}
}

// IsBaiduShare 判断链接 / 文本是否为百度网盘分享（pan.baidu.com / yun.baidu.com / yuntu.baidu.com / eyun.baidu.com）。
func IsBaiduShare(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.Contains(lower, "pan.baidu.com") ||
		strings.Contains(lower, "yun.baidu.com") ||
		strings.Contains(lower, "yuntu.baidu.com") ||
		strings.Contains(lower, "eyun.baidu.com")
}

// BaiduShareID 从分享链接 / 文本解析百度分享码（surl）与提取码。
//
// 支持：
//   - https://pan.baidu.com/s/<code>?pwd=xxxx
//   - https://pan.baidu.com/share/init?surl=<code>（surl 缺前导 1 时自动补齐）
//   - https://eyun.baidu.com/s/<code>、yun.baidu.com 等同形链接
//   - 文本里「提取码: xxxx / 提取码：xxxx / ?password=xxxx」
//
// 返回的 surl 统一保留分享码原样（/s/ 路径形态，一般以前导 1 开头）。
func BaiduShareID(raw string) (surl, pwd string, err error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", "", errors.New("netdisk: 百度分享链接为空")
	}
	// 提取码：显式「提取码: xxxx」文案优先于 URL query。
	if m := extractCodeTextRe.FindStringSubmatch(text); m != nil {
		pwd = strings.ToLower(m[1])
	}
	// 找出文本中的 URL。
	m := extractURLTextRe.FindString(text)
	if m == "" {
		// 兜底：整段文本当链接解析（share/init?surl= 形态可能没有 http 前缀）。
		m = text
	}
	u, perr := url.Parse(strings.TrimSpace(m))
	if perr != nil || u.Host == "" {
		return "", "", fmt.Errorf("netdisk: 无法从链接解析百度分享码: %s", raw)
	}
	if !IsBaiduShare(u.Host) {
		return "", "", fmt.Errorf("netdisk: 非百度网盘链接: %s", u.Host)
	}
	if pwd == "" {
		pwd = strings.ToLower(strings.TrimSpace(u.Query().Get("pwd")))
		if pwd == "" {
			pwd = strings.ToLower(strings.TrimSpace(u.Query().Get("password")))
		}
	}
	// 形态 1：/s/<code>
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(segs)-0; i++ {
		if segs[i] == "s" && i+1 < len(segs) && segs[i+1] != "" {
			return segs[i+1], pwd, nil
		}
	}
	// 形态 2：/share/init?surl=<code>（缺前导 1 时补齐）
	code := u.Query().Get("surl")
	if code != "" {
		if !strings.HasPrefix(code, "1") {
			code = "1" + code
		}
		return code, pwd, nil
	}
	return "", "", fmt.Errorf("netdisk: 无法从链接解析百度分享码: %s", raw)
}

// extractCodeTextRe 匹配文本里的「提取码: xxxx」类文案；extractURLTextRe 匹配文本里的首个 URL。
var (
	extractCodeTextRe = regexp.MustCompile(`(?i)(?:提取码|提取碼|提取密码|访问码|訪問碼|密码|密碼)\s*[:：=]?\s*([a-z0-9]{4,12})`)
	extractURLTextRe  = regexp.MustCompile(`(?i)https?://[^\s<>"'\p{Han}，。；、（）【】]+`)
)

// BaiduEntry 是百度账号目录中的一项（/api/list）。
type BaiduEntry struct {
	FSID  int64
	Path  string
	Name  string
	Size  int64
	IsDir bool
}

// BaiduShareFile 是百度分享目录中的一项（/share/list，带转存所需 fs_id）。
type BaiduShareFile struct {
	FSID  int64
	Path  string
	Name  string
	Size  int64
	IsDir bool
}

// BaiduShareMeta 是分享的转存定位信息（shareid + uk，/share/list 顶层回带）。
type BaiduShareMeta struct {
	ShareID string
	UK      string
}

// baiduQuery 组装统一查询参数（app_id / clienttype / web，对齐网页版请求形态）。
func baiduQuery(extra url.Values) url.Values {
	q := url.Values{
		"app_id":     {"250528"},
		"web":        {"1"},
		"clienttype": {"0"},
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	return q
}

// do 发一个请求并检查 errno 包络，返回原始响应体（部分接口无独立 data 字段）。
func (b *Baidu) do(ctx context.Context, cookie, method, path string, extra url.Values, form url.Values) ([]byte, error) {
	u := strings.TrimRight(b.Base, "/") + path
	if q := baiduQuery(extra); len(q) > 0 {
		u += "?" + q.Encode()
	}
	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return nil, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", b.UA)
	req.Header.Set("Origin", "https://pan.baidu.com")
	req.Header.Set("Referer", "https://pan.baidu.com/")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	hc := b.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 百度请求失败(%s %s): %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	// 业务失败可能以 HTTP 4xx/5xx 返回 JSON 包络（如 HTTP 403 + errno -6 未登录），
	// 所以先解包络再判状态码。
	var env struct {
		Errno int `json:"errno"`
	}
	uerr := json.Unmarshal(raw, &env)
	if uerr == nil {
		if env.Errno != 0 {
			return nil, &ErrBaiduAPI{Errno: env.Errno, Message: baiduErrnoText(env.Errno) + " body=" + snippet(raw), Status: resp.StatusCode}
		}
	} else if resp.StatusCode != 200 {
		return nil, &ErrBaiduAPI{Errno: resp.StatusCode, Message: "HTTP " + strconv.Itoa(resp.StatusCode) + " body=" + snippet(raw), Status: resp.StatusCode}
	}
	if resp.StatusCode != 200 && uerr == nil {
		// errno=0 但 HTTP 非 200：按 HTTP 状态处理。
		return nil, &ErrBaiduAPI{Errno: resp.StatusCode, Message: "HTTP " + strconv.Itoa(resp.StatusCode), Status: resp.StatusCode}
	}
	return raw, nil
}

// baiduErrnoText 是 errno 的人类可读口径（社区通用，非官方文档）。
func baiduErrnoText(errno int) string {
	switch errno {
	case 0:
		return "成功"
	case 12:
		return "目标已存在 / 部分文件已转存"
	case 105:
		return "分享链接错误"
	case -9:
		return "提取码错误"
	case -6:
		return "未登录（凭据失效）"
	case 111:
		return "登录态过期"
	case -62:
		return "请求过多，需滑块验证（风控）"
	case -70:
		return "操作频繁（风控）"
	default:
		return "errno=" + strconv.Itoa(errno)
	}
}

// baiduCookie 合并用户 Cookie 与 BDCLND（提取码校验后下发的 sekey）。
func baiduCookie(cookie, randsk string) string {
	if randsk == "" {
		return cookie
	}
	if strings.Contains(cookie, "BDCLND=") {
		return cookie
	}
	if cookie == "" {
		return "BDCLND=" + randsk
	}
	return cookie + "; BDCLND=" + randsk
}

// ShareVerify 校验提取码，返回 BDCLND 应填的 sekey（randsk）。无提取码的公开分享可跳过。
func (b *Baidu) ShareVerify(ctx context.Context, cookie, surl, pwd string) (string, error) {
	form := url.Values{"pwd": {pwd}}
	extra := url.Values{"surl": {surl}, "t": {strconv.FormatInt(time.Now().UnixMilli(), 10)}}
	raw, err := b.do(ctx, cookie, "POST", "/share/verify", extra, form)
	if err != nil {
		return "", err
	}
	var out struct {
		Randsk string `json:"randsk"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("netdisk: 百度提取码校验解析失败: %w", err)
	}
	return out.Randsk, nil
}

// ShareList 取分享某一目录（root=true 为根）的文件清单；顶层带回 shareid/uk（转存定位用）。
func (b *Baidu) ShareList(ctx context.Context, cookie, surl, randsk, dir string, root bool) ([]BaiduShareFile, BaiduShareMeta, error) {
	extra := url.Values{"shorturl": {surl}}
	if root {
		extra.Set("root", "1")
	} else {
		extra.Set("dir", dir)
	}
	raw, err := b.do(ctx, baiduCookie(cookie, randsk), "GET", "/share/list", extra, nil)
	if err != nil {
		return nil, BaiduShareMeta{}, err
	}
	var out struct {
		ShareID string `json:"shareid"`
		UK      string `json:"uk"`
		List    []struct {
			FSID  int64  `json:"fs_id"`
			Path  string `json:"path"`
			Name  string `json:"server_filename"`
			Size  int64  `json:"size"`
			IsDir int    `json:"isdir"`
		} `json:"list"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, BaiduShareMeta{}, fmt.Errorf("netdisk: 百度分享列表解析失败: %w", err)
	}
	files := make([]BaiduShareFile, 0, len(out.List))
	for _, it := range out.List {
		name := it.Name
		if name == "" {
			name = baiduBaseName(it.Path)
		}
		files = append(files, BaiduShareFile{FSID: it.FSID, Path: it.Path, Name: name, Size: it.Size, IsDir: it.IsDir == 1})
	}
	return files, BaiduShareMeta{ShareID: out.ShareID, UK: out.UK}, nil
}

// TransferShare 把分享内指定 fs_id 的文件转存到自己账号的 toPath 目录。
// sekey 为 ShareVerify 返回的 randsk（无提取码分享为空）；转存为同步接口（errno=0 即完成）。
func (b *Baidu) TransferShare(ctx context.Context, cookie, randsk, shareID, uk, toPath string, fsids []int64) error {
	if shareID == "" || uk == "" {
		return errors.New("netdisk: 百度转存缺少 shareid/uk（真实接口形态需实测回填）")
	}
	fsidJSON, _ := json.Marshal(fsids)
	form := url.Values{
		"path":     {toPath},
		"fsidlist": {string(fsidJSON)},
	}
	extra := url.Values{
		"shareid": {shareID},
		"from":    {uk},
		"sekey":   {randsk},
		"ondup":   {"newcopy"},
		"async":   {"1"},
	}
	_, err := b.do(ctx, cookie, "POST", "/share/transfer", extra, form)
	return err
}

// BDStoken 取网页版 CSRF token（建目录 / 删除等写操作需要）。
func (b *Baidu) BDStoken(ctx context.Context, cookie string) (string, error) {
	extra := url.Values{"fields": {`["bdstoken"]`}}
	raw, err := b.do(ctx, cookie, "GET", "/api/gettemplatevariable", extra, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Result struct {
			BDStoken string `json:"bdstoken"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("netdisk: 百度 bdstoken 解析失败: %w", err)
	}
	if out.Result.BDStoken == "" {
		return "", errors.New("netdisk: 百度 bdstoken 为空")
	}
	return out.Result.BDStoken, nil
}

// ListOwn 列出自己账号某目录（dir 为绝对路径）。
func (b *Baidu) ListOwn(ctx context.Context, cookie, dir string) ([]BaiduEntry, error) {
	extra := url.Values{
		"dir":   {dir},
		"order": {"name"},
		"desc":  {"0"},
		"num":   {"1000"},
	}
	raw, err := b.do(ctx, cookie, "GET", "/api/list", extra, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		List []struct {
			FSID  int64  `json:"fs_id"`
			Path  string `json:"path"`
			Name  string `json:"server_filename"`
			Size  int64  `json:"size"`
			IsDir int    `json:"isdir"`
		} `json:"list"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("netdisk: 百度列目录解析失败: %w", err)
	}
	files := make([]BaiduEntry, 0, len(out.List))
	for _, it := range out.List {
		name := it.Name
		if name == "" {
			name = baiduBaseName(it.Path)
		}
		files = append(files, BaiduEntry{FSID: it.FSID, Path: it.Path, Name: name, Size: it.Size, IsDir: it.IsDir == 1})
	}
	return files, nil
}

// CreateDir 在自己账号创建目录（已存在 errno=-8 视为成功，幂等）。
func (b *Baidu) CreateDir(ctx context.Context, cookie, path string) error {
	token, err := b.BDStoken(ctx, cookie)
	if err != nil {
		return err
	}
	form := url.Values{
		"path":       {path},
		"isdir":      {"1"},
		"block_list": {`[]`},
	}
	_, err = b.do(ctx, cookie, "POST", "/api/create", url.Values{"a": {"commit"}, "bdstoken": {token}}, form)
	if err != nil {
		var ae *ErrBaiduAPI
		if errors.As(err, &ae) && ae.Errno == -8 {
			return nil // 目录已存在
		}
		return err
	}
	return nil
}

// EnsureDir 逐级确保目录存在（缺则建）。
func (b *Baidu) EnsureDir(ctx context.Context, cookie, p string) error {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return nil
	}
	cur := ""
	for _, name := range strings.Split(clean, "/") {
		if cur == "" {
			cur = "/" + name
		} else {
			cur = cur + "/" + name
		}
		if err := b.CreateDir(ctx, cookie, cur); err != nil {
			return err
		}
	}
	return nil
}

// FindPath 按绝对路径解析自己账号里的条目（根为 "/"）。不存在返回 ErrBaiduAPI(404)。
func (b *Baidu) FindPath(ctx context.Context, cookie, p string) (*BaiduEntry, error) {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return &BaiduEntry{Path: "/", IsDir: true}, nil
	}
	var found *BaiduEntry
	for _, name := range strings.Split(clean, "/") {
		dir := "/"
		if found != nil && found.IsDir {
			dir = strings.TrimRight(found.Path, "/") + "/"
		}
		entries, err := b.ListOwn(ctx, cookie, dir)
		if err != nil {
			return nil, err
		}
		found = nil
		for i := range entries {
			if entries[i].Name == name {
				e := entries[i]
				found = &e
				break
			}
		}
		if found == nil {
			return nil, &ErrBaiduAPI{Errno: 404, Message: "路径不存在: " + p, Status: 404}
		}
	}
	return found, nil
}

// BaiduDownload 是取直链结果。
type BaiduDownload struct {
	FSID        int64
	FileName    string
	Size        int64
	DownloadURL string
}

// DownloadURL 按文件 fs_id 取下载直链（dlink）。下载 dlink 需带 Cookie + 浏览器 UA + Referer。
func (b *Baidu) DownloadURL(ctx context.Context, cookie string, fsid int64) (*BaiduDownload, error) {
	if fsid <= 0 {
		return nil, errors.New("netdisk: 百度取直链缺少 fs_id")
	}
	fsidJSON, _ := json.Marshal([]int64{fsid})
	form := url.Values{
		"fidlist": {string(fsidJSON)},
		"type":    {"dlink"},
	}
	raw, err := b.do(ctx, cookie, "POST", "/api/download", nil, form)
	if err != nil {
		return nil, err
	}
	var out struct {
		Dlink []struct {
			FSID     int64  `json:"fs_id"`
			Dlink    string `json:"dlink"`
			Filename string `json:"filename"`
			Size     int64  `json:"size"`
		} `json:"dlink"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Dlink) == 0 {
		return nil, fmt.Errorf("netdisk: 百度取直链解析失败 (raw=%.200s)", string(raw))
	}
	it := out.Dlink[0]
	if it.Dlink == "" {
		return nil, fmt.Errorf("netdisk: 百度取直链未返回 dlink: %.200s", string(raw))
	}
	return &BaiduDownload{FSID: it.FSID, FileName: it.Filename, Size: it.Size, DownloadURL: it.Dlink}, nil
}

// DeleteFiles 删除自己账号里的路径列表（异步任务，errno=0 即受理成功）。
func (b *Baidu) DeleteFiles(ctx context.Context, cookie string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	token, err := b.BDStoken(ctx, cookie)
	if err != nil {
		return err
	}
	filelistJSON, _ := json.Marshal(paths)
	form := url.Values{
		"filelist": {string(filelistJSON)},
		"async":    {"1"},
	}
	_, err = b.do(ctx, cookie, "POST", "/api/filemanager", url.Values{"a": {"delete"}, "bdstoken": {token}}, form)
	return err
}

// DeletePath 删除自己账号里的单个路径（FindPath + DeleteFiles 组合，供适配器用）。
func (b *Baidu) DeletePath(ctx context.Context, cookie, p string) error {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return nil // 根目录不可删
	}
	return b.DeleteFiles(ctx, cookie, []string{"/" + clean})
}

// baiduBaseName 从绝对路径里取文件名。
func baiduBaseName(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}
