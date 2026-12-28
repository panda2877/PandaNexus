package netdisk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

// OfflineTask 是 115 云离线任务状态（BR-1 需求细化 §5.3）。
type OfflineTask struct {
	TaskID  string
	Name    string
	Size    string
	State   string // pending | running | done | failed
	Percent int
	Err     string
}

// p115OfflineBase 可注入的 115 云离线接口 base；为空时跟随 p115WebBase（便于 httptest 单测）。
var p115OfflineBase string

// SetOfflineBaseURL 设置 115 云离线接口 base URL（空字符串恢复默认 webapi.115.com）。
// 单测可指向 httptest.Server；进程内全局生效，测试结束应恢复。
func SetOfflineBaseURL(u string) {
	p115OfflineBase = strings.TrimRight(strings.TrimSpace(u), "/")
}

func (p *P115) offlineBaseURL() string {
	if b := strings.TrimRight(strings.TrimSpace(p115OfflineBase), "/"); b != "" {
		return b
	}
	return strings.TrimRight(p115WebBase, "/")
}

func (p *P115) offlineHTTPClient() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return http.DefaultClient
}

type offlineEnvelope struct {
	State   *bool           `json:"state"`
	Success *bool           `json:"success"`
	Errno   any             `json:"errno"`
	Code    any             `json:"code"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
	TaskID  any             `json:"task_id"`
	Taskid  any             `json:"taskid"`
	ID      any             `json:"id"`
}

func offlineMsg(env offlineEnvelope) string {
	for _, s := range []string{env.Error, env.Message, env.Msg} {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func offlineCode(env offlineEnvelope) int {
	c := intOf(env.Code)
	if c == 0 {
		c = intOf(env.Errno)
	}
	return c
}

func (env offlineEnvelope) ok() bool {
	if env.State != nil {
		return *env.State
	}
	if env.Success != nil {
		return *env.Success
	}
	if env.Errno != nil || env.Code != nil {
		return offlineCode(env) == 0
	}
	return len(env.Data) > 0
}

// offlineFriendlyError 把 115 业务错误映射为明确的中文失败原因（BR-R3 不静默）。
func offlineFriendlyError(code int, raw string) error {
	raw = strings.TrimSpace(raw)
	low := strings.ToLower(raw)
	containsAny := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(low, s) {
				return true
			}
		}
		return false
	}
	var msg string
	switch {
	case containsAny("容量", "空间不足", "空间已满", "空间不够", "超出", "配额", "no space", "storage", "quota", "full"):
		msg = "115 云离线失败：存储空间不足（容量超限）"
	case containsAny("已存在", "任务存在", "已添加", "重复", "already exist", "duplicate"):
		msg = "115 云离线失败：任务已存在"
	case containsAny("审核", "和谐", "违规", "敏感", "屏蔽", "禁止", "不可离线", "无法离线", "censor", "blocked", "forbidden"):
		msg = "115 云离线失败：资源不可离线（审核/和谐或不可离线）"
	case containsAny("未登录", "请登录", "登录", "失效", "cookie", "401", "403", "unauthorized"):
		msg = "115 云离线失败：未登录或登录已失效"
	case containsAny("风控", "频繁", "限流", "访问受限", "too many", "rate limit", "429"):
		msg = "115 云离线失败：触发风控或请求过于频繁"
	case containsAny("参数", "param", "invalid", "链接", "磁力", "种子", "格式", "url"):
		msg = "115 云离线失败：参数错误（链接或种子无效）"
	default:
		if raw != "" {
			msg = "115 云离线失败：" + raw
		} else if code != 0 {
			msg = fmt.Sprintf("115 云离线失败（code=%d）", code)
		} else {
			msg = "115 云离线失败：115 未返回成功状态"
		}
	}
	return &ErrP115API{Code: code, Msg: msg}
}

func (p *P115) readOfflineResponse(resp *http.Response, op string) (offlineEnvelope, []byte, error) {
	var env offlineEnvelope
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		code := resp.StatusCode
		raw := strings.TrimSpace(string(body))
		if raw == "" {
			raw = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return env, body, offlineFriendlyError(code, raw)
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return env, body, fmt.Errorf("netdisk: %s响应解析失败: %v body=%q", op, err, truncate(string(body), 200))
	}
	return env, body, nil
}

// OfflineAddURL 提交磁力 / 种子直链到 115 云离线，返回 115 任务 ID。
func (p *P115) OfflineAddURL(ctx context.Context, cookie, rawURL string) (string, error) {
	if strings.TrimSpace(rawURL) == "" {
		return "", &ErrP115API{Msg: "115 云离线失败：参数错误（链接为空）"}
	}
	form := url.Values{
		"urls":       {rawURL},
		"ac":         {"add_task_urls"},
		"wp_path_id": {"0"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST", p.offlineBaseURL()+"/offline/add_task_urls", strings.NewReader(form))
	if err != nil {
		return "", err
	}
	p.setWebHeaders(req, cookie, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.offlineHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("netdisk: 115 云离线提交请求失败: %w", err)
	}
	env, body, err := p.readOfflineResponse(resp, "云离线提交")
	if err != nil {
		return "", err
	}
	if !env.ok() {
		code, msg := offlineErrInfo(env, body)
		return "", offlineFriendlyError(code, msg)
	}
	return extractOfflineTaskID(env)
}

// OfflineAddTorrent 上传 .torrent 文件到 115 云离线，返回 115 任务 ID。
func (p *P115) OfflineAddTorrent(ctx context.Context, cookie string, torrent []byte, name string) (string, error) {
	if len(torrent) == 0 {
		return "", &ErrP115API{Msg: "115 云离线失败：参数错误（种子文件为空）"}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "upload.torrent"
	} else if !strings.Contains(strings.ToLower(name), ".torrent") {
		name += ".torrent"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(torrent); err != nil {
		return "", err
	}
	_ = mw.WriteField("ac", "add_task_torrent")
	_ = mw.WriteField("wp_path_id", "0")
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.offlineBaseURL()+"/offline/add_task_torrent", &buf)
	if err != nil {
		return "", err
	}
	p.setWebHeaders(req, cookie, "")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := p.offlineHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("netdisk: 115 云离线上传种子请求失败: %w", err)
	}
	env, body, err := p.readOfflineResponse(resp, "云离线上传种子")
	if err != nil {
		return "", err
	}
	if !env.ok() {
		code, msg := offlineErrInfo(env, body)
		return "", offlineFriendlyError(code, msg)
	}
	return extractOfflineTaskID(env)
}

// OfflineList 查询 115 云离线任务列表。
func (p *P115) OfflineList(ctx context.Context, cookie string) ([]OfflineTask, error) {
	q := url.Values{"ac": {"get_list"}, "page": {"1"}, "limit": {"100"}, "offset": {"0"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", p.offlineBaseURL()+"/offline/get_list?"+q, nil)
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, "")
	resp, err := p.offlineHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 云离线列表请求失败: %w", err)
	}
	env, body, err := p.readOfflineResponse(resp, "云离线列表")
	if err != nil {
		return nil, err
	}
	if !env.ok() {
		code, msg := offlineErrInfo(env, body)
		return nil, offlineFriendlyError(code, msg)
	}
	rawTasks := extractOfflineTaskArray(env.Data)
	out := make([]OfflineTask, 0, len(rawTasks))
	for _, raw := range rawTasks {
		obj, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ot := OfflineTask{}
		ot.TaskID = anyToString(firstMapVal(obj, "task_id", "taskid", "id"))
		ot.Name = anyToString(firstMapVal(obj, "name", "title", "file_name"))
		ot.Size = anyToString(firstMapVal(obj, "size", "file_size"))
		rawStatus := firstMapVal(obj, "status", "state")
		percent := anyToInt(firstMapVal(obj, "percent", "percentDone", "percent_done", "progress"))
		ot.Percent = percent
		ot.State = mapOfflineState(rawStatus, percent)
		ot.Err = anyToString(firstMapVal(obj, "errmsg", "err_msg", "error", "message", "msg", "reminder"))
		if ot.State == "failed" && ot.Err == "" {
			ot.Err = "115 云离线下载失败"
		}
		out = append(out, ot)
	}
	return out, nil
}

func offlineErrInfo(env offlineEnvelope, body []byte) (int, string) {
	code := offlineCode(env)
	msg := offlineMsg(env)
	if msg == "" {
		code, msg = offlineErrorInData(env.Data, code)
	}
	if msg == "" {
		msg = truncate(strings.TrimSpace(string(body)), 200)
	}
	return code, msg
}

// offlineErrorInData 从 data 对象/数组中的失败项提取 code 与 msg。
func offlineErrorInData(raw json.RawMessage, defaultCode int) (int, string) {
	if len(raw) == 0 {
		return defaultCode, ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return defaultCode, ""
	}
	var visit func(any) (int, string)
	visit = func(x any) (int, string) {
		switch t := x.(type) {
		case []any:
			for _, item := range t {
				if c, m := visit(item); m != "" {
					return c, m
				}
			}
		case map[string]any:
			if st, has := t["state"]; has && !anyToBool(st) {
				c := anyToInt(firstMapVal(t, "errno", "code", "err"))
				m := anyToString(firstMapVal(t, "error", "message", "msg"))
				if c == 0 {
					c = defaultCode
				}
				return c, m
			}
			for _, k := range []string{"data", "tasks", "list", "task"} {
				if sub, ok := t[k]; ok {
					if c, m := visit(sub); m != "" {
						return c, m
					}
				}
			}
		}
		return defaultCode, ""
	}
	c, m := visit(v)
	if c == 0 {
		c = defaultCode
	}
	return c, m
}

// extractOfflineTaskID 从响应中提取 115 任务 ID（兼容顶层 / data 对象 / data 数组 / data 字符串）。
func extractOfflineTaskID(env offlineEnvelope) (string, error) {
	if id := anyToString(firstMapVal(map[string]any{
		"task_id": env.TaskID, "taskid": env.Taskid, "id": env.ID,
	}, "task_id", "taskid", "id")); id != "" {
		return id, nil
	}
	if len(env.Data) == 0 {
		return "", nil
	}
	var v any
	if err := json.Unmarshal(env.Data, &v); err != nil {
		return "", nil
	}
	id, err := taskIDFromAny(v)
	if err != nil {
		return "", err
	}
	return id, nil
}

func taskIDFromAny(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x), nil
	case []any:
		for _, item := range x {
			id, err := taskIDFromAny(item)
			if err != nil {
				return "", err
			}
			if id != "" {
				return id, nil
			}
		}
	case map[string]any:
		if st, has := x["state"]; has && !anyToBool(st) {
			code := anyToInt(firstMapVal(x, "errno", "code"))
			msg := anyToString(firstMapVal(x, "error", "message", "msg"))
			if msg == "" {
				msg = "115 云离线失败"
			}
			return "", offlineFriendlyError(code, msg)
		}
		if id := anyToString(firstMapVal(x, "task_id", "taskid", "id")); id != "" {
			return id, nil
		}
		for _, k := range []string{"data", "task", "tasks", "list"} {
			if sub, ok := x[k]; ok {
				if id, err := taskIDFromAny(sub); err != nil {
					return "", err
				} else if id != "" {
					return id, nil
				}
			}
		}
	}
	return "", nil
}

// extractOfflineTaskArray 兼容 data 直接为数组或包裹在 tasks/data/list 里的对象。
func extractOfflineTaskArray(raw json.RawMessage) []any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	switch x := v.(type) {
	case []any:
		return x
	case map[string]any:
		for _, k := range []string{"tasks", "data", "list"} {
			if arr, ok := x[k].([]any); ok {
				return arr
			}
		}
		if firstMapVal(x, "task_id", "taskid", "id") != nil {
			return []any{x}
		}
	}
	return nil
}

func firstMapVal(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
				continue
			}
			return v
		}
	}
	return nil
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", x))
	}
}

func anyToInt(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		var n int
		fmt.Sscanf(strings.TrimSpace(strings.TrimSuffix(x, "%")), "%d", &n)
		return n
	}
	return 0
}

func anyToBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		l := strings.ToLower(strings.TrimSpace(x))
		return l == "true" || l == "1" || l == "ok" || l == "success"
	case float64:
		return x != 0
	case int:
		return x != 0
	}
	return false
}

func mapOfflineState(raw any, percent int) string {
	switch x := raw.(type) {
	case float64:
		switch int(x) {
		case 2:
			return "done"
		case -1:
			return "failed"
		case 1:
			return "running"
		case 0:
			return "pending"
		}
	case int:
		return mapOfflineState(float64(x), percent)
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		switch s {
		case "2", "done", "success", "completed", "complete", "完成", "已完成", "下载成功":
			return "done"
		case "-1", "failed", "fail", "error", "失败", "下载失败":
			return "failed"
		case "1", "running", "downloading", "下载中", "进行中":
			return "running"
		case "0", "pending", "waiting", "allocating", "分配中", "等待中", "提交中":
			return "pending"
		}
	}
	if percent >= 100 {
		return "done"
	}
	return "pending"
}
