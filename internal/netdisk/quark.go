package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 夸克网盘客户端（BR-2 §2 / M-3）。
//
// 接口面（2026-12 社区实测口径，待 M-3 真机回填）：
//   - 列目录   GET  {Base}/file/sort?pdir_fid=&_page=&_size=&_fetch_total=1
//   - 建目录   POST {Base}/file                  {"pdir_fid","file_name"}
//   - 分享令牌 POST {ShareBase}/share/sharepage/token        {"pwd_id","passcode"}
//   - 分享详情 GET  {ShareBase}/share/sharepage/detail        pwd_id+stoken+pdir_fid
//   - 转存     POST {Base}/share/sharepage/save              fid_list/fid_token_list/to_pdir_fid/pwd_id/stoken
//   - 任务查询 GET  {Base}/task?task_id=&retry_index=
//   - 取直链   POST {Base}/file/download                    {"fids":[...]}
//   - 删除     POST {Base}/file/delete                       {"fid_list":[...]}
//
// 统一查询参数 pr=ucpro&fr=pc；统一响应包络 {status,code,message,data}，code!=0 为业务失败。

// QuarkBase 是夸克 PC 端主 API 基址。
const QuarkBase = "https://drive-pc.quark.cn/1/clouddrive"

// QuarkShareBase 是夸克分享域 API 基址（部分部署走 drive-h / drive.quark.cn）。
const QuarkShareBase = "https://drive-h.quark.cn/1/clouddrive"

// QuarkDefaultUA 是夸克 PC 客户端 UA（取链、下载都要求带上，否则被风控）。
const QuarkDefaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.56 Chrome/100.0.4896.160 Electron/18.3.5.12-a038f7b798 Safari/537.36 Channel/pckk_other_ch"

// ErrQuarkAPI 是夸克接口返回的业务失败（code != 0）。
type ErrQuarkAPI struct {
	Code    int
	Message string
	Status  int
}

func (e *ErrQuarkAPI) Error() string {
	return fmt.Sprintf("netdisk: 夸克接口失败 code=%d status=%d msg=%q", e.Code, e.Status, e.Message)
}

// ErrCode 实现 transfer.apiCoder（业务错误码，供错误分类用）。
func (e *ErrQuarkAPI) ErrCode() int { return e.Code }

// HTTPStatus 实现 transfer.apiStatuser（HTTP 状态码，供错误分类用）。
func (e *ErrQuarkAPI) HTTPStatus() int { return e.Status }

// Quark 是夸克网盘客户端（cookie 由调用方传入）。
type Quark struct {
	UA        string
	HTTP      *http.Client
	Base      string
	ShareBase string
}

// NewQuark 构造夸克客户端。
func NewQuark() *Quark {
	return &Quark{
		UA:        QuarkDefaultUA,
		HTTP:      &http.Client{Timeout: 20 * time.Second},
		Base:      QuarkBase,
		ShareBase: QuarkShareBase,
	}
}

// QuarkEntry 是夸克目录中的一项。
type QuarkEntry struct {
	ID       string
	ParentID string
	Name     string
	Size     int64
	IsDir    bool
}

// QuarkShareFile 是夸克分享详情中的一项（带转存所需 token）。
type QuarkShareFile struct {
	FID   string
	Token string
	Name  string
	Size  int64
	IsDir bool
}

// QuarkTask 是夸克异步任务状态（转存 / 删除都走它）。
type QuarkTask struct {
	TaskID     string
	Status     int  // 0 进行中 / 1 进行中 / 2 完成 / 3 失败 / 4 暂停
	Finish     bool // data.finish
	ErrMsg     string
	TopFIDs    []string // data.save_as.save_as_select_top_fids（转存成功落盘顶层 fid）
	RawStatus  string
	RawMessage string
}

// quarkQuery 组装统一查询参数（pr/fr + 防缓存时间戳）。
func quarkQuery(extra url.Values) url.Values {
	q := url.Values{
		"pr":           {"ucpro"},
		"fr":           {"pc"},
		"uc_param_str": {""},
		"__dt":         {"1000"},
		"__t":          {strconv.FormatInt(time.Now().UnixMilli(), 10)},
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	return q
}

// do 发一个请求并解出包络的 data 字段。
func (q *Quark) do(ctx context.Context, cookie, method, base, path string, extra url.Values, body any) (json.RawMessage, error) {
	u := strings.TrimRight(base, "/") + path
	if len(extra) > 0 {
		u += "?" + quarkQuery(extra).Encode()
	} else {
		u += "?" + quarkQuery(nil).Encode()
	}
	var bodyReader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = strings.NewReader(string(buf))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", q.UA)
	req.Header.Set("Origin", "https://pan.quark.cn")
	req.Header.Set("Referer", "https://pan.quark.cn/")
	req.Header.Set("Cookie", cookie)
	hc := q.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 夸克请求失败(%s %s): %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env struct {
		Status  int             `json:"status"`
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	// 业务失败常以 HTTP 404/400 返回 JSON 包络（如 code=41019 分享地址已过期），
	// 所以先解包络再判状态码。
	if uerr := json.Unmarshal(raw, &env); uerr != nil {
		if resp.StatusCode != 200 {
			return nil, &ErrQuarkAPI{Code: resp.StatusCode, Message: "HTTP " + strconv.Itoa(resp.StatusCode) + " body=" + snippet(raw), Status: resp.StatusCode}
		}
		return nil, fmt.Errorf("netdisk: 夸克响应解析失败(%s): %w", path, uerr)
	}
	if env.Code != 0 || (env.Status != 0 && env.Status != 200) {
		code := env.Code
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &ErrQuarkAPI{Code: code, Message: strings.TrimSpace(env.Message), Status: resp.StatusCode}
	}
	if resp.StatusCode != 200 {
		return nil, &ErrQuarkAPI{Code: resp.StatusCode, Message: "HTTP " + strconv.Itoa(resp.StatusCode), Status: resp.StatusCode}
	}
	return env.Data, nil
}

// snippet 截断响应体，便于错误信息里定位问题（不含敏感数据，仅服务端返回）。
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// QuarkAuthExpired 判断错误是否属于「未登录 / 凭据失效」。
func QuarkAuthExpired(err error) bool {
	var ae *ErrQuarkAPI
	if errors.As(err, &ae) {
		return ae.Code == 31001 || ae.Code == 14001
	}
	return false
}

// ListDir 列出夸克目录（pdirFid 为空视为根 0）。自动翻页，最多 2000 项。
func (q *Quark) ListDir(ctx context.Context, cookie, pdirFid string) ([]QuarkEntry, error) {
	if pdirFid == "" {
		pdirFid = "0"
	}
	var out []QuarkEntry
	for page := 1; page <= 20; page++ {
		extra := url.Values{
			"pdir_fid":        {pdirFid},
			"_page":           {strconv.Itoa(page)},
			"_size":           {"100"},
			"_fetch_total":    {"1"},
			"_fetch_sub_dirs": {"0"},
			"_sort":           {"file_type:asc,file_name:asc"},
		}
		data, err := q.do(ctx, cookie, "GET", q.Base, "/file/sort", extra, nil)
		if err != nil {
			return nil, err
		}
		var pageData struct {
			List []struct {
				FID       string `json:"fid"`
				ParentFID string `json:"pdir_fid"`
				Name      string `json:"file_name"`
				Size      int64  `json:"size"`
				Dir       bool   `json:"dir"`
				FileType  int    `json:"file_type"`
			} `json:"list"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(data, &pageData); err != nil {
			return nil, fmt.Errorf("netdisk: 夸克列目录解析失败: %w", err)
		}
		for _, it := range pageData.List {
			out = append(out, QuarkEntry{
				ID: it.FID, ParentID: it.ParentFID, Name: it.Name, Size: it.Size,
				IsDir: it.Dir || it.FileType == 0,
			})
		}
		if len(pageData.List) < 100 {
			break
		}
		if pageData.Total > 0 && len(out) >= pageData.Total {
			break
		}
	}
	return out, nil
}

// CreateDir 在 parentFid 下建目录，返回新目录 fid。
func (q *Quark) CreateDir(ctx context.Context, cookie, parentFid, name string) (string, error) {
	if parentFid == "" {
		parentFid = "0"
	}
	body := map[string]any{
		"pdir_fid":      parentFid,
		"file_name":     name,
		"dir_path":      "",
		"dir_init_lock": false,
	}
	data, err := q.do(ctx, cookie, "POST", q.Base, "/file", nil, body)
	if err != nil {
		return "", err
	}
	var out struct {
		FID string `json:"fid"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("netdisk: 夸克建目录解析失败: %w", err)
	}
	if out.FID == "" {
		return "", fmt.Errorf("netdisk: 夸克建目录未返回 fid: %s", string(data))
	}
	return out.FID, nil
}

// FindPath 按绝对路径解析 fid（根为 "/"）。不存在返回 ErrNotFound 类错误。
func (q *Quark) FindPath(ctx context.Context, cookie, p string) (string, bool, error) {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return "0", true, nil
	}
	fid := "0"
	isDir := true
	for _, name := range strings.Split(clean, "/") {
		entries, err := q.ListDir(ctx, cookie, fid)
		if err != nil {
			return "", false, err
		}
		found := false
		for _, e := range entries {
			if e.Name == name {
				fid, isDir, found = e.ID, e.IsDir, true
				break
			}
		}
		if !found {
			return "", false, &ErrQuarkAPI{Code: 404, Message: "路径不存在: " + p}
		}
	}
	return fid, isDir, nil
}

// EnsureDir 逐级确保目录存在（缺则建），返回目录 fid。
func (q *Quark) EnsureDir(ctx context.Context, cookie, p string) (string, error) {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return "0", nil
	}
	fid := "0"
	for _, name := range strings.Split(clean, "/") {
		entries, err := q.ListDir(ctx, cookie, fid)
		if err != nil {
			return "", err
		}
		next := ""
		for _, e := range entries {
			if e.Name == name && e.IsDir {
				next = e.ID
				break
			}
		}
		if next == "" {
			next, err = q.CreateDir(ctx, cookie, fid, name)
			if err != nil {
				return "", err
			}
		}
		fid = next
	}
	return fid, nil
}

// ShareToken 取分享访问令牌（同时验证分享是否有效）。
func (q *Quark) ShareToken(ctx context.Context, cookie, pwdID, passcode string) (string, error) {
	body := map[string]any{
		"pwd_id":                            pwdID,
		"passcode":                          passcode,
		"support_visit_limit_private_share": true,
	}
	data, err := q.do(ctx, cookie, "POST", q.ShareBase, "/share/sharepage/token", nil, body)
	if err != nil {
		return "", err
	}
	var out struct {
		Stoken string `json:"stoken"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("netdisk: 夸克分享令牌解析失败: %w", err)
	}
	if out.Stoken == "" {
		return "", fmt.Errorf("netdisk: 夸克分享令牌为空")
	}
	return out.Stoken, nil
}

// ShareDetail 取分享某一目录（pdirFid 空为根）的文件清单。
func (q *Quark) ShareDetail(ctx context.Context, cookie, pwdID, stoken, pdirFid string) ([]QuarkShareFile, error) {
	if pdirFid == "" {
		pdirFid = "0"
	}
	extra := url.Values{
		"ver":                       {"2"},
		"pwd_id":                    {pwdID},
		"stoken":                    {stoken},
		"pdir_fid":                  {pdirFid},
		"force":                     {"0"},
		"_page":                     {"1"},
		"_size":                     {"100"},
		"_fetch_total":              {"1"},
		"_sort":                     {"file_type:asc,file_name:asc"},
		"fetch_share_full_path":     {"0"},
		"fetch_relate_conversation": {"0"},
	}
	data, err := q.do(ctx, cookie, "GET", q.ShareBase, "/share/sharepage/detail", extra, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		List []struct {
			FID      string `json:"fid"`
			Token    string `json:"share_fid_token"`
			Name     string `json:"file_name"`
			Size     int64  `json:"size"`
			Dir      bool   `json:"dir"`
			FileType int    `json:"file_type"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("netdisk: 夸克分享详情解析失败: %w", err)
	}
	res := make([]QuarkShareFile, 0, len(out.List))
	for _, it := range out.List {
		res = append(res, QuarkShareFile{
			FID: it.FID, Token: it.Token, Name: it.Name, Size: it.Size,
			IsDir: it.Dir || it.FileType == 0,
		})
	}
	return res, nil
}

// SaveShare 转存分享内的指定文件到 toPdirFid，返回异步 task_id。
func (q *Quark) SaveShare(ctx context.Context, cookie, pwdID, stoken, toPdirFid string, fids, tokens []string) (string, error) {
	body := map[string]any{
		"fid_list":       fids,
		"fid_token_list": tokens,
		"to_pdir_fid":    toPdirFid,
		"pwd_id":         pwdID,
		"stoken":         stoken,
		"pdir_fid":       "0",
		"pdir_save_all":  false,
		"exclude_fids":   []string{},
		"scene":          "link",
	}
	data, err := q.do(ctx, cookie, "POST", q.Base, "/share/sharepage/save", nil, body)
	if err != nil {
		return "", err
	}
	var out struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("netdisk: 夸克转存解析失败: %w", err)
	}
	if out.TaskID == "" {
		return "", fmt.Errorf("netdisk: 夸克转存未返回 task_id: %s", string(data))
	}
	return out.TaskID, nil
}

// Task 查询异步任务状态。
func (q *Quark) Task(ctx context.Context, cookie, taskID string) (*QuarkTask, error) {
	extra := url.Values{"task_id": {taskID}, "retry_index": {"0"}}
	data, err := q.do(ctx, cookie, "GET", q.Base, "/task", extra, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		TaskID  string `json:"task_id"`
		Status  int    `json:"status"`
		Finish  bool   `json:"finish"`
		Message string `json:"message"`
		SaveAs  struct {
			TopFIDs []string `json:"save_as_select_top_fids"`
			Msg     string   `json:"message"`
		} `json:"save_as"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("netdisk: 夸克任务解析失败: %w", err)
	}
	t := &QuarkTask{
		TaskID: out.TaskID, Status: out.Status, Finish: out.Finish,
		TopFIDs: out.SaveAs.TopFIDs, ErrMsg: out.SaveAs.Msg,
	}
	if t.TaskID == "" {
		t.TaskID = taskID
	}
	if t.ErrMsg == "" && (out.Status == 3) {
		t.ErrMsg = out.Message
	}
	return t, nil
}

// WaitTask 轮询任务直到终态（finish / status 2 / 3 / 4）。
func (q *Quark) WaitTask(ctx context.Context, cookie, taskID string, timeout time.Duration) (*QuarkTask, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		t, err := q.Task(ctx, cookie, taskID)
		if err != nil {
			return nil, err
		}
		if t.Finish || t.Status == 2 || t.Status == 3 || t.Status == 4 {
			if t.Status == 3 {
				msg := t.ErrMsg
				if msg == "" {
					msg = "夸克任务失败（status=3）"
				}
				return t, &ErrQuarkAPI{Code: 3, Message: msg}
			}
			return t, nil
		}
		if time.Now().After(deadline) {
			return t, fmt.Errorf("netdisk: 夸克任务超时 task_id=%s", taskID)
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// QuarkDownload 是夸克取链结果。
type QuarkDownload struct {
	FID         string
	FileName    string
	Size        int64
	DownloadURL string
}

// DownloadURL 按文件 fid 取下载直链。
func (q *Quark) DownloadURL(ctx context.Context, cookie, fid string) (*QuarkDownload, error) {
	body := map[string]any{"fids": []string{fid}}
	data, err := q.do(ctx, cookie, "POST", q.Base, "/file/download", nil, body)
	if err != nil {
		return nil, err
	}
	var items []struct {
		FID         string `json:"fid"`
		FileName    string `json:"file_name"`
		Size        int64  `json:"size"`
		DownloadURL string `json:"download_url"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		// 兼容 data 为对象（含 list 字段）的形态
		var obj struct {
			List []struct {
				FID         string `json:"fid"`
				FileName    string `json:"file_name"`
				Size        int64  `json:"size"`
				DownloadURL string `json:"download_url"`
			} `json:"list"`
		}
		if err2 := json.Unmarshal(data, &obj); err2 != nil || len(obj.List) == 0 {
			return nil, fmt.Errorf("netdisk: 夸克取链解析失败: %w (raw=%.200s)", err, string(data))
		}
		items = obj.List
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("netdisk: 夸克取链返回空列表")
	}
	it := items[0]
	if it.DownloadURL == "" {
		return nil, fmt.Errorf("netdisk: 夸克取链未返回 download_url: %.200s", string(data))
	}
	return &QuarkDownload{FID: it.FID, FileName: it.FileName, Size: it.Size, DownloadURL: it.DownloadURL}, nil
}

// DeleteFiles 删除文件/目录（fid 列表），返回异步 task_id。
func (q *Quark) DeleteFiles(ctx context.Context, cookie string, fids []string) (string, error) {
	body := map[string]any{"action_type": 2, "filelist": fids, "exclude_fids": []string{}}
	data, err := q.do(ctx, cookie, "POST", q.Base, "/file/delete", nil, body)
	if err != nil {
		return "", err
	}
	var out struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("netdisk: 夸克删除解析失败: %w", err)
	}
	return out.TaskID, nil
}

// QuarkShareID 从句分享链接解析 pwd_id 与提取码。
// 支持 https://pan.quark.cn/s/<id>?pwd=xxxx 及带 #/list/share 的形态。
func QuarkShareID(shareURL string) (pwdID, passcode string, err error) {
	raw := strings.TrimSpace(shareURL)
	if raw == "" {
		return "", "", errors.New("netdisk: 夸克分享链接为空")
	}
	u, perr := url.Parse(raw)
	if perr != nil {
		return "", "", fmt.Errorf("netdisk: 夸克分享链接解析失败: %w", perr)
	}
	// 提取码：query 的 pwd 或 fragment 里的 pwd
	q := u.Query()
	passcode = q.Get("pwd")
	if passcode == "" {
		if frag := u.Fragment; strings.Contains(frag, "pwd=") {
			if i := strings.Index(frag, "pwd="); i >= 0 {
				rest := frag[i+len("pwd="):]
				for j := 0; j < len(rest); j++ {
					if rest[j] == '&' || rest[j] == '#' {
						rest = rest[:j]
						break
					}
				}
				passcode = rest
			}
		}
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(segs)-1; i++ {
		if segs[i] == "s" && segs[i+1] != "" {
			return segs[i+1], passcode, nil
		}
	}
	// 兜底：链接里直接给 pwd_id 参数
	if id := q.Get("pwd_id"); id != "" {
		return id, passcode, nil
	}
	return "", "", fmt.Errorf("netdisk: 无法从链接解析夸克分享 id: %s", raw)
}
