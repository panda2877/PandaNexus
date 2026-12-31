// netdisk.go 网盘账号绑定页面（BR-2 §2 / BR-5）：115 扫码绑定（QR 登录）、验活、解绑。
package server

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"pandanexus/internal/netdisk"
)

// pendingQR 是一张已下发、等待手机端确认的二维码。key = uid。
type pendingQR struct {
	QR        netdisk.QR
	App       string
	CreatedAt time.Time
}

// ---------- 页面 ----------

type netdiskView struct {
	P115Bound   bool
	P115Status  string
	P115User    string
	P115Since   string
	QuarkBound  bool
	QuarkStatus string
	Err         string
	// 115 目录纳管（LitePan/OpenList 模式）：三个槽位当前选定值与 config 兜底展示。
	Msg      string
	DirSlots []p115DirSlotView
}

// p115DirSlotView 是 /netdisk 页一个目录槽位的展示状态。
type p115DirSlotView struct {
	Slot     string // download|inbox|library
	Label    string
	Set      bool // app_setting 已选定
	CID      string
	Path     string
	Fallback string // 未选定时的兜底说明（config 值或行为说明）
}

func (s *Server) handleNetdiskPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "netdisk", "netdisk", "网盘", s.netdiskView(r))
}

func (s *Server) netdiskView(r *http.Request) netdiskView {
	v := netdiskView{P115Status: "unbound", Msg: strings.TrimSpace(r.URL.Query().Get("msg"))}
	if s.cred == nil {
		v.Err = "凭据存储不可用"
		return v
	}
	rows, err := s.st.ListCredentials(r.Context())
	if err != nil {
		return v
	}
	for _, c := range rows {
		switch c.Name {
		case "p115":
			v.P115Bound = true
			v.P115Status = c.Status
			v.P115Since = c.UpdatedAt
			if cookie, err := s.cred.GetCookie(r.Context(), "p115"); err == nil {
				v.P115User = userIDOf(cookie)
			}
		case "quark":
			v.QuarkBound = true
			v.QuarkStatus = c.Status
		}
	}
	// 目录纳管：读 app_setting 三个槽位 + config 兜底展示。
	v.DirSlots = s.p115DirSlotViews(r.Context())
	return v
}

// p115DirSlotViews 组装三个槽位的展示状态（app_setting 已选值 / config 兜底说明）。
func (s *Server) p115DirSlotViews(ctx context.Context) []p115DirSlotView {
	cfgCID := strings.TrimSpace(s.cfg.Netdisk.P115OrganizeCID)
	slots := []p115DirSlotView{
		{Slot: p115SlotDownload, Label: "云下载目录", Fallback: "未选择 · config 兜底 cid " + cfgCID},
		{Slot: p115SlotInbox, Label: "待整理目录", Fallback: "未选择 · config 兜底 cid " + cfgCID},
		{Slot: p115SlotLibrary, Label: "已整理目录", Fallback: "未选择 · 整理产出将落在 115 根目录下"},
	}
	for i := range slots {
		if cid, path, ok := s.p115DirSetting(ctx, slots[i].Slot); ok {
			slots[i].Set, slots[i].CID, slots[i].Path = true, cid, path
		}
	}
	return slots
}

// userIDOf 从 UID 值（形如 12345678_A1_xxxxxxxx）里取出用户号。
func userIDOf(cookie string) string {
	ck := netdisk.ParseCookies(cookie)
	if i := strings.IndexByte(ck.UID, '_'); i > 0 {
		return ck.UID[:i]
	}
	return ck.UID
}

// ---------- 接口 ----------

// POST /netdisk/p115/qr — 申请二维码（JSON）。
func (s *Server) handleP115QRStart(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	app := strings.TrimSpace(r.FormValue("app"))
	if app == "" {
		app = "alipaymini"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	qr, err := s.p115.StartQR(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	png, err := qrcode.Encode(qr.URL, qrcode.Medium, 280)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.qrMu.Lock()
	s.qrPending[qr.UID] = pendingQR{QR: qr, App: app, CreatedAt: time.Now()}
	// 清理超过 10 分钟的旧二维码
	for uid, p := range s.qrPending {
		if time.Since(p.CreatedAt) > 10*time.Minute {
			delete(s.qrPending, uid)
		}
	}
	s.qrMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"uid":       qr.UID,
		"app":       app,
		"qr_url":    qr.URL,
		"qr_png":    "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		"expires_s": 300,
	})
}

// GET /netdisk/p115/qr/status?uid=... — 轮询扫码状态；确认后就换 Cookie 并加密入库。
func (s *Server) handleP115QRStatus(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	s.qrMu.Lock()
	p, ok := s.qrPending[uid]
	s.qrMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"status": "expired", "message": "二维码不存在或已过期"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	st, err := s.p115.PollQR(ctx, p.QR)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "waiting", "message": "轮询失败，稍后重试: " + err.Error()})
		return
	}
	if st.Confirmed {
		ck, err := s.p115.ExchangeQR(ctx, p.App, uid)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "message": err.Error()})
			return
		}
		if s.cred == nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "message": "凭据存储不可用"})
			return
		}
		if err := s.cred.SetCookie(ctx, "p115", ck.String()); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "message": "保存凭据失败: " + err.Error()})
			return
		}
		s.qrMu.Lock()
		delete(s.qrPending, uid)
		s.qrMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "confirmed", "bound": true,
			"user": userIDOf(ck.String()), "message": "绑定成功",
		})
		return
	}
	msg := st.Message
	// 90038 = 请扫描二维码（等待扫码）
	switch {
	case st.Code == 90038:
		writeJSON(w, http.StatusOK, map[string]any{"status": "waiting", "message": "等待扫码"})
	case strings.Contains(msg, "过期") || strings.Contains(msg, "失效") || strings.Contains(msg, "取消") || strings.Contains(msg, "超时"):
		s.qrMu.Lock()
		delete(s.qrPending, uid)
		s.qrMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"status": "expired", "message": msg})
	default:
		// 其余状态（如已扫描待确认）把服务端 message 直接回显
		writeJSON(w, http.StatusOK, map[string]any{"status": "scanned", "message": msg, "code": st.Code})
	}
}

// POST /netdisk/p115/unbind — 解绑 115。
func (s *Server) handleP115Unbind(w http.ResponseWriter, r *http.Request) {
	if s.st != nil {
		_ = s.st.DeleteCredential(r.Context(), "p115")
	}
	http.Redirect(w, r, "/netdisk", http.StatusSeeOther)
}

// POST /netdisk/quark/cookie — 绑定夸克 Cookie（BR-2 §2：夸克只做中转）。
func (s *Server) handleQuarkCookieBind(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	cookie := strings.TrimSpace(r.FormValue("cookie"))
	if s.cred == nil || s.st == nil {
		http.Error(w, "凭据存储不可用", http.StatusServiceUnavailable)
		return
	}
	if cookie == "" {
		http.Redirect(w, r, "/netdisk", http.StatusSeeOther)
		return
	}
	if err := s.cred.SetCookie(r.Context(), "quark", cookie); err != nil {
		http.Error(w, "保存失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	_ = s.cred.SetStatus(r.Context(), "quark", "ok")
	http.Redirect(w, r, "/netdisk", http.StatusSeeOther)
}

// POST /netdisk/quark/unbind — 解绑夸克。
func (s *Server) handleQuarkUnbind(w http.ResponseWriter, r *http.Request) {
	if s.st != nil {
		_ = s.st.DeleteCredential(r.Context(), "quark")
	}
	http.Redirect(w, r, "/netdisk", http.StatusSeeOther)
}

// POST /netdisk/p115/check — 用 check/sso 验活（JSON）。
func (s *Server) handleP115Check(w http.ResponseWriter, r *http.Request) {
	if s.cred == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "凭据存储不可用"})
		return
	}
	cookie, err := s.cred.GetCookie(r.Context(), "p115")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "message": "尚未绑定"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	ok, msg, err := s.p115.CheckCookie(ctx, cookie)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "message": err.Error()})
		return
	}
	state := "ok"
	if !ok {
		state = "auth_invalid"
	}
	_ = s.cred.SetStatus(r.Context(), "p115", state)
	writeJSON(w, http.StatusOK, map[string]any{"valid": ok, "message": msg, "status": state})
}

// ---------- 模板 ----------

// 防止未使用告警（保留占位，避免 import 抖动）。
