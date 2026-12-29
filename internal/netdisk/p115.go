// Package netdisk 封装网盘账号绑定（BR-2 §2 / BR-5）：目前实现 115 扫码登录（QR 绑定）。
//
// 流程（对照 115公开接口实测，2026-12-27 已在 xibei16g 验证可达）：
//  1. GET  https://qrcodeapi.115.com/api/1.0/web/1.0/token/   → {uid,time,sign,qrcode}
//  2. GET  https://qrcodeapi.115.com/api/1.0/web/1.0/status?uid=&time=&sign=
//     → state=true 表示确认成功；state=false 时 code/message 表示状态（90038 请扫描二维码）
//  3. POST https://passportapi.115.com/app/1.0/{app}/1.0/login/qrcode/
//     form: account={uid}&app={app} → data.cookie {UID,CID,SEID,KID}
//  4. GET  https://passportapi.115.com/app/1.0/web/1.0/check/sso （带 Cookie）验活
//
// 说明：
//   - app 选型默认 alipaymini：web 端登录会被浏览器踢下线，且 web 端最易触发风控；
//     alipaymini / wechatmini / tv 用户几乎不会自然登录，cookie 实质长效。
//   - UA 必须前后一致（同一 UA 用于扫码、换 cookie、后续 API 调用），115 风控绑定 UA。
package netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultUA 是 115 接口统一使用的 User-Agent（全程一致）。
const DefaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// ErrNotConfirmed 表示二维码还没确认。
var ErrNotConfirmed = errors.New("netdisk: 二维码尚未确认")

// P115 是 115 网盘客户端（扫码绑定 + Cookie 校验）。
type P115 struct {
	UA       string
	HTTP     *http.Client
	QRBase   string // 默认 https://qrcodeapi.115.com
	PassBase string // 默认 https://passportapi.115.com
	// WebBase 可覆盖 webapi base（测试用）；空则用默认 p115WebBase。
	WebBase string
	// UploadBase 可覆盖上传业务接口 base（测试用）；空则用默认 uploadAPIBase。
	UploadBase string
	// OSSBase 可覆盖 OSS 请求 base（测试用，如 http://127.0.0.1:PORT）；空则按 bucket+endpoint 拼。
	OSSBase string
	// OfflinePathID 是 115 云离线目标目录 id（表单 wp_path_id = 115「待整理目录」cid）。
	// 空则回退 "0"（115 默认离线目录）。由配置 netdisk.p115_organize_cid 注入。
	OfflinePathID string
}

// NewP115 构造 115 客户端。
func NewP115() *P115 {
	return &P115{
		UA:       DefaultUA,
		HTTP:     &http.Client{Timeout: 15 * time.Second},
		QRBase:   "https://qrcodeapi.115.com",
		PassBase: "https://passportapi.115.com",
	}
}

// QR 是一张待扫的登录二维码。
type QR struct {
	UID  string `json:"uid"`
	Time int64  `json:"time"`
	Sign string `json:"sign"`
	URL  string `json:"url"` // https://115.com/scan/dg-<uid>
}

// QRState 是扫码状态轮询结果。
type QRState struct {
	Confirmed bool   `json:"confirmed"`
	Code      int    `json:"code"`
	Message   string `json:"message"`
}

// Cookies 是绑定得到的 115 凭证。
type Cookies struct {
	UID  string
	CID  string
	SEID string
	KID  string
}

// String 序列化为 115 习惯的 Cookie 头形式（四字段全存）。
func (c Cookies) String() string {
	parts := make([]string, 0, 4)
	for _, kv := range [][2]string{{"UID", c.UID}, {"CID", c.CID}, {"SEID", c.SEID}, {"KID", c.KID}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}
	return strings.Join(parts, "; ")
}

// ParseCookies 从 Cookie 串解析四字段。
func ParseCookies(raw string) Cookies {
	var c Cookies
	for _, seg := range strings.Split(raw, ";") {
		seg = strings.TrimSpace(seg)
		i := strings.IndexByte(seg, '=')
		if i <= 0 {
			continue
		}
		k, v := strings.TrimSpace(seg[:i]), strings.TrimSpace(seg[i+1:])
		switch k {
		case "UID":
			c.UID = v
		case "CID":
			c.CID = v
		case "SEID":
			c.SEID = v
		case "KID":
			c.KID = v
		}
	}
	return c
}

// StartQR 申请一张登录二维码令牌。
func (p *P115) StartQR(ctx context.Context) (QR, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", p.QRBase+"/api/1.0/web/1.0/token/", nil)
	if err != nil {
		return QR{}, err
	}
	req.Header.Set("User-Agent", p.UA)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Accept", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return QR{}, fmt.Errorf("netdisk: 获取二维码失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		State int    `json:"state"`
		Code  int    `json:"code"`
		Msg   string `json:"message"`
		Data  struct {
			UID    string `json:"uid"`
			Time   int64  `json:"time"`
			Sign   string `json:"sign"`
			QRCode string `json:"qrcode"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return QR{}, fmt.Errorf("netdisk: 二维码响应解析失败: %w", err)
	}
	if env.Data.UID == "" {
		return QR{}, fmt.Errorf("netdisk: 获取二维码失败: code=%d %s", env.Code, env.Msg)
	}
	return QR{UID: env.Data.UID, Time: env.Data.Time, Sign: env.Data.Sign, URL: env.Data.QRCode}, nil
}

// PollQR 查询扫码状态。state=true 表示手机端已确认（可以换 Cookie）。
func (p *P115) PollQR(ctx context.Context, qr QR) (QRState, error) {
	u := p.QRBase + "/api/1.0/web/1.0/status?" + url.Values{
		"uid": {qr.UID}, "time": {fmt.Sprintf("%d", qr.Time)}, "sign": {qr.Sign},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return QRState{}, err
	}
	req.Header.Set("User-Agent", p.UA)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Accept", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return QRState{}, fmt.Errorf("netdisk: 轮询扫码状态失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		State   any    `json:"state"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return QRState{}, fmt.Errorf("netdisk: 扫码状态响应解析失败: %w", err)
	}
	st := QRState{Code: env.Code, Message: env.Message}
	switch v := env.State.(type) {
	case bool:
		st.Confirmed = v
	case float64:
		st.Confirmed = v == 1
	case string:
		st.Confirmed = v == "1" || strings.EqualFold(v, "true")
	}
	return st, nil
}

// ExchangeQR 在手机端确认后换取 Cookie（四字段）。
func (p *P115) ExchangeQR(ctx context.Context, app, uid string) (Cookies, error) {
	if app == "" {
		app = "alipaymini"
	}
	form := url.Values{"account": {uid}, "app": {app}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST",
		p.PassBase+"/app/1.0/"+app+"/1.0/login/qrcode/", strings.NewReader(form))
	if err != nil {
		return Cookies{}, err
	}
	req.Header.Set("User-Agent", p.UA)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return Cookies{}, fmt.Errorf("netdisk: 换取 Cookie 失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		State any    `json:"state"`
		Code  int    `json:"code"`
		Msg   string `json:"message"`
		Err   string `json:"error"`
		Data  struct {
			Cookie map[string]string `json:"cookie"`
			UserID any               `json:"user_id"` // 实测可能为数字而非字符串，按 any 兼容
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return Cookies{}, fmt.Errorf("netdisk: 换取 Cookie 响应解析失败: %w", err)
	}
	ck := env.Data.Cookie
	if ck == nil || ck["UID"] == "" {
		msg := env.Msg
		if msg == "" {
			msg = env.Err
		}
		return Cookies{}, fmt.Errorf("netdisk: 换取 Cookie 失败: code=%d %s", env.Code, msg)
	}
	return Cookies{UID: ck["UID"], CID: ck["CID"], SEID: ck["SEID"], KID: ck["KID"]}, nil
}

// CheckCookie 用 check/sso 廉价验活。返回 (valid, message, err)。
func (p *P115) CheckCookie(ctx context.Context, cookie string) (bool, string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", p.PassBase+"/app/1.0/web/1.0/check/sso", nil)
	if err != nil {
		return false, "", err
	}
	req.Header.Set("User-Agent", p.UA)
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("netdisk: 验活请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	var env struct {
		State   any    `json:"state"`
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			UserID any `json:"user_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return false, "", nil // 无法判定，按无效处理但不算错误
	}
	// 实测语义（2026-12-27，xibei16g）：
	//   有效   {"state":0,"check_ssd":true,"data":{"user_id":594267360,...}}
	//   无效   {"state":1,"code":40101032,"message":"请重新登录"}
	// 即 state=0 才表示有效；state=1 是「已重新登录/失败」。
	ok := false
	switch v := env.State.(type) {
	case bool:
		ok = !v
	case float64:
		ok = v == 0
	case string:
		ok = v == "0" || v == ""
	}
	if env.Code != 0 || env.Data.UserID == nil {
		ok = false
	}
	msg := env.Message
	if msg == "" {
		if ok {
			msg = "有效"
		} else {
			msg = "无效"
		}
	}
	return ok, msg, nil
}
