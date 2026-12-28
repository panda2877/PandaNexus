package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// UploadResult 是 115 上传完成（回调登记）后的结果。
type UploadResult struct {
	FileID   string
	PickCode string
	SHA1     string
	Size     int64
	Raw      string
}

// uploadAPIBase 是 115 上传业务接口 base（便于测试替换）。
var uploadAPIBase = "https://uplb.115.com"

// sampleInitResp 是 /3.0/sampleinitupload.php 的明文响应（≤5 GiB 极简路径）。
type sampleInitResp struct {
	Object    string `json:"object"`
	AccessID  string `json:"accessid"`
	Host      string `json:"host"`
	Policy    string `json:"policy"`
	Signature string `json:"signature"`
	Callback  string `json:"callback"`
	Expire    int64  `json:"expire"`
	State     *bool  `json:"state"`
	Error     string `json:"error"`
	Errno     string `json:"errno"`
}

// UploadFile 上传一个文件到 115 指定目录 cid（M-2）。
//
// 走 115 的极简路径：/3.0/sampleinitupload.php（明文表单，仅 Cookie）→ 一次 multipart POST 到 OSS host。
// 上限 5 GiB（policy content-length-range），不做秒传/续传。响应即回调登记结果（file_id/pick_code）。
func (p *P115) UploadFile(ctx context.Context, cookie, cid, name string, r io.Reader, size int64) (*UploadResult, error) {
	if cid == "" {
		return nil, errors.New("netdisk: 上传目标目录 cid 为空")
	}
	uid := cookieValue(cookie, "UID")
	if uid == "" {
		return nil, errors.New("netdisk: cookie 缺少 UID")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("netdisk: 上传文件名称为空")
	}
	if size < 0 {
		return nil, errors.New("netdisk: 上传文件大小非法")
	}

	form := url.Values{
		"userid":   {uid},
		"filename": {name},
		"filesize": {fmt.Sprintf("%d", size)},
		"target":   {"U_1_" + cid},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadAPIBase+"/3.0/sampleinitupload.php", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.setWebHeaders(req, cookie, uploadUA)
	initResp, err := p.doUploadJSON(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传初始化失败: %w", err)
	}
	var init sampleInitResp
	if err := json.Unmarshal(initResp, &init); err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传初始化响应解析失败: %w", err)
	}
	if init.State != nil && !*init.State {
		return nil, &ErrP115API{Msg: "上传初始化失败: " + firstNonEmpty(init.Error, init.Errno, string(initResp))}
	}
	if init.Host == "" || init.Object == "" || init.AccessID == "" || init.Policy == "" || init.Signature == "" {
		return nil, fmt.Errorf("netdisk: 115 上传初始化响应缺少字段: %s", string(initResp))
	}
	if init.Expire > 0 && time.Now().Unix() > init.Expire {
		return nil, errors.New("netdisk: 115 上传凭证已过期")
	}

	// 一次 multipart/form-data POST 到 OSS host；字段顺序：key, policy, OSSAccessKeyId,
	// success_action_status, callback, signature, file（file 必须最后）。
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	writeErr := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if err != nil {
				pw.CloseWithError(err)
			} else {
				pw.Close()
			}
			writeErr <- err
		}()
		fields := [][2]string{
			{"key", init.Object},
			{"policy", init.Policy},
			{"OSSAccessKeyId", init.AccessID},
			{"success_action_status", "200"},
			{"callback", init.Callback},
			{"signature", init.Signature},
		}
		for _, kv := range fields {
			if err = mw.WriteField(kv[0], kv[1]); err != nil {
				return
			}
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuote(name)))
		h.Set("Content-Type", "application/octet-stream")
		part, perr := mw.CreatePart(h)
		if perr != nil {
			err = perr
			return
		}
		if _, err = io.Copy(part, r); err != nil {
			return
		}
		err = mw.Close()
	}()

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, init.Host, pr)
	if err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("User-Agent", uploadUA)
	upReq.ContentLength = -1

	upResp, err := (&http.Client{Timeout: 0}).Do(upReq)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传请求失败: %w", err)
	}
	defer upResp.Body.Close()
	body, rerr := io.ReadAll(upResp.Body)
	if rerr != nil {
		return nil, fmt.Errorf("netdisk: 读取 115 上传响应失败: %w", rerr)
	}
	// 关闭 pipe 让写协程退出，避免泄漏。
	_ = pr.CloseWithError(io.ErrClosedPipe)
	<-writeErr
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return nil, fmt.Errorf("netdisk: 115 上传失败 HTTP %d: %s", upResp.StatusCode, truncate(string(body), 300))
	}
	return parseUploadResult(body, cid, size)
}

// uploadUA 是 115 上传接口使用的客户端 UA。
const uploadUA = "Mozilla/5.0 115disk/36.2.28 115Browser/36.2.28 115wangpan_android/36.2.28"

func (p *P115) doUploadJSON(ctx context.Context, req *http.Request) ([]byte, error) {
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return body, nil
}

func parseUploadResult(body []byte, cid string, size int64) (*UploadResult, error) {
	var env struct {
		State   bool            `json:"state"`
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
		Data    map[string]any  `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传回调响应解析失败: %w (%s)", err, truncate(string(body), 200))
	}
	if !env.State {
		return nil, fmt.Errorf("netdisk: 115 上传登记失败: %s (%s)", env.Message, truncate(string(body), 300))
	}
	d := env.Data
	fileID := anyString(d["file_id"])
	pickCode := anyString(d["pick_code"])
	if fileID == "" || pickCode == "" {
		return nil, fmt.Errorf("netdisk: 115 上传登记结果缺少 file_id/pick_code: %s", truncate(string(body), 300))
	}
	gotSize := anyInt64(d["file_size"])
	if gotSize != 0 && gotSize != size {
		return nil, fmt.Errorf("netdisk: 115 上传登记大小不一致: got %d want %d", gotSize, size)
	}
	gotCID := anyString(d["cid"])
	if gotCID != "" && gotCID != cid {
		return nil, fmt.Errorf("netdisk: 115 上传登记目录不一致: got %s want %s", gotCID, cid)
	}
	return &UploadResult{FileID: fileID, PickCode: pickCode, SHA1: anyString(d["sha1"]), Size: size, Raw: string(body)}, nil
}

// anyString 宽容地把 JSON 值转为字符串（115 部分字段会返回数字串）。
func anyString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprintf("%.0f", x)
	case json.Number:
		return x.String()
	case bool:
		return fmt.Sprintf("%t", x)
	}
	return ""
}

// anyInt64 宽容地把 JSON 值转为 int64。
func anyInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		var n int64
		_, _ = fmt.Sscanf(x, "%d", &n)
		return n
	}
	return 0
}

// cookieValue 从 Cookie 头字符串里取指定 name 的值（0 值返回空串）。
func cookieValue(cookie, name string) string {
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if ok && strings.TrimSpace(k) == name {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func escapeQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}
