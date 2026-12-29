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
	BaiduBound  bool
	BaiduStatus string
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
	render(w, "netdisk", "netdisk", "网盘", s.netdiskView(r))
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
		case "baidu":
			v.BaiduBound = true
			v.BaiduStatus = c.Status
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

// POST /netdisk/baidu/cookie — 绑定百度 Cookie（BR-1 百度落地：只做中转，跨盘复制用）。
func (s *Server) handleBaiduCookieBind(w http.ResponseWriter, r *http.Request) {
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
	if err := s.cred.SetCookie(r.Context(), "baidu", cookie); err != nil {
		http.Error(w, "保存失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	_ = s.cred.SetStatus(r.Context(), "baidu", "ok")
	http.Redirect(w, r, "/netdisk", http.StatusSeeOther)
}

// POST /netdisk/baidu/unbind — 解绑百度。
func (s *Server) handleBaiduUnbind(w http.ResponseWriter, r *http.Request) {
	if s.st != nil {
		_ = s.st.DeleteCredential(r.Context(), "baidu")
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

func init() {
	addPage("netdisk", `<h1>网盘账号绑定</h1>
<p class="sub">绑定后中枢即可代你在网盘侧取链、转存与整理。凭据以 AES-GCM 加密存储，不进报告/日志/快照。</p>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">115 网盘</h3>
  {{if .P115Bound}}
    <p>状态：{{if eq .P115Status "ok"}}<span class="ok">已绑定</span>{{else if eq .P115Status "auth_invalid"}}<span class="bad">凭据已失效，请重新扫码绑定</span>{{else if eq .P115Status "rate_limited"}}<span class="warn">被风控限流</span>{{else}}<span class="warn">{{.P115Status}}</span>{{end}}
       {{if .P115User}} · 账号 <code>{{.P115User}}</code>{{end}}
       {{if .P115Since}} · 更新于 <span class="sub">{{.P115Since}}</span>{{end}}</p>
    <p>
      <button onclick="checkP115()">检测有效性</button>
      <span id="check-result" class="sub"></span>
      <form class="inline" method="post" action="/netdisk/p115/unbind" onsubmit="return confirm('确认解绑 115 ？')"><button>解绑</button></form>
    </p>
  {{else}}
    <p>状态：<span class="warn">未绑定</span></p>
  {{end}}

  <div style="margin-top:12px">
    <label class="sub">登录端类型：</label>
    <select id="app">
      <option value="alipaymini" selected>支付宝小程序（推荐，长效）</option>
      <option value="wechatmini">微信小程序</option>
      <option value="tv">TV</option>
      <option value="web">Web（易被浏览器登录踢下线）</option>
    </select>
    <button onclick="startQR()">扫码绑定 115</button>
  </div>

  <div id="qr-box" style="display:none;margin-top:14px;text-align:center">
    <img id="qr-img" src="" width="220" height="220" style="background:#fff;padding:8px;border-radius:10px">
    <div id="qr-status" class="sub" style="margin-top:6px">等待扫码…</div>
  </div>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">115 目录选择</h3>
  {{if .Msg}}<p class="sub">{{.Msg}}</p>{{end}}
  {{if not .P115Bound}}
    <p class="warn">未绑定 115 凭据：请先扫码绑定上方「115 网盘」。未绑定时目录选择不可用，本地开发可继续使用 config 兜底值。</p>
  {{end}}
  <p class="sub">在 115 目录树里点选目录后保存；选定值优先于 config.yaml（config 仅作兜底）。改动会影响：云离线提交目标（云下载）、整理扫描入口（待整理）、整理产出根（已整理）。</p>
  <table style="margin-top:8px">
    <thead><tr><th>槽位</th><th>当前选定</th><th></th></tr></thead>
    <tbody>
      {{range .DirSlots}}
      <tr>
        <td>{{.Label}}</td>
        <td>{{if .Set}}<span class="ok">{{.Path}}</span>（cid {{.CID}}）{{else}}<span class="warn">{{.Fallback}}</span>{{end}}</td>
        <td><button onclick="openDirPicker('{{.Slot}}')">选择</button></td>
      </tr>
      {{end}}
    </tbody>
  </table>
  <div id="dir-picker" style="display:none;margin-top:12px;border:1px solid var(--border,#333);border-radius:8px;padding:10px">
    <div>
      <span id="dir-crumbs" class="sub"></span>
      <button onclick="closeDirPicker()">关闭</button>
    </div>
    <div id="dir-list" style="margin-top:8px;max-height:260px;overflow:auto"></div>
    <div style="margin-top:8px">
      <button onclick="pickCurrent()">选这个目录</button>
      <span id="dir-picker-msg" class="sub"></span>
    </div>
  </div>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">夸克网盘</h3>
  {{if .QuarkBound}}
    <p>状态：{{if eq .QuarkStatus "ok"}}<span class="ok">已绑定</span>{{else if eq .QuarkStatus "auth_invalid"}}<span class="bad">凭据已失效，请重新绑定 Cookie</span>{{else if eq .QuarkStatus "rate_limited"}}<span class="warn">被风控限流</span>{{else}}<span class="warn">{{.QuarkStatus}}</span>{{end}}</p>
    <form class="inline" method="post" action="/netdisk/quark/unbind" onsubmit="return confirm('确认解绑夸克？')"><button>解绑</button></form>
  {{else}}
    <p>状态：<span class="warn">未绑定</span> <span class="sub">（夸克只做中转；转存/直链/删除接口待实测回填 M-3）</span></p>
  {{end}}
  <form method="post" action="/netdisk/quark/cookie" style="margin-top:10px">
    <p class="sub">粘贴夸克 Cookie（仅加密保存在本机，不落日志/报告）</p>
    <p><input type="text" name="cookie" placeholder="__pus=...; __puus=..." style="width:80%" required> <button>保存</button></p>
  </form>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">百度网盘</h3>
  {{if .BaiduBound}}
    <p>状态：{{if eq .BaiduStatus "ok"}}<span class="ok">已绑定</span>{{else if eq .BaiduStatus "auth_invalid"}}<span class="bad">凭据已失效，请重新绑定 Cookie</span>{{else if eq .BaiduStatus "rate_limited"}}<span class="warn">被风控限流</span>{{else}}<span class="warn">{{.BaiduStatus}}</span>{{end}}</p>
    <form class="inline" method="post" action="/netdisk/baidu/unbind" onsubmit="return confirm('确认解绑百度？')"><button>解绑</button></form>
  {{else}}
    <p>状态：<span class="warn">未绑定</span> <span class="sub">（百度只做中转：分享转存到自己账号后取直链下载，不作为可播放源）</span></p>
  {{end}}
  <form method="post" action="/netdisk/baidu/cookie" style="margin-top:10px">
    <p class="sub">粘贴百度 Cookie（BDUSS 必需，STOKEN 建议一并带上；仅加密保存在本机，不落日志/报告）</p>
    <p><input type="text" name="cookie" placeholder="BDUSS=...; STOKEN=..." style="width:80%" required> <button>保存</button></p>
  </form>
</div>

<script>
let pollTimer = null;
let currentUID = null;

// ---- 115 目录选择器（懒加载目录树，fetch 只读 API）----
let dirSlot = null;          // 当前选择的槽位 download|inbox|library
let dirStack = [];           // 面包屑栈 [{cid,name}]

async function openDirPicker(slot) {
  dirSlot = slot;
  dirStack = [{cid:'0', name:'根目录'}];
  document.getElementById('dir-picker').style.display = 'block';
  document.getElementById('dir-picker-msg').textContent = '';
  await loadDirLevel('0');
}

function closeDirPicker() {
  document.getElementById('dir-picker').style.display = 'none';
  dirSlot = null;
}

async function loadDirLevel(cid) {
  const list = document.getElementById('dir-list');
  const msg = document.getElementById('dir-picker-msg');
  msg.textContent = '加载中…';
  list.innerHTML = '';
  renderCrumbs();
  try {
    const r = await fetch('/api/v1/netdisk/p115/dirs?parent_cid=' + encodeURIComponent(cid));
    const j = await r.json();
    if (!j.state) { msg.textContent = '加载失败: ' + (j.error || '未知错误'); return; }
    msg.textContent = '';
    if (!j.items || j.items.length === 0) {
      list.innerHTML = '<p class="sub">（空目录）</p>';
      return;
    }
    for (const it of j.items) {
      const row = document.createElement('div');
      const a = document.createElement('a');
      a.href = '#';
      a.textContent = '📁 ' + it.name;
      a.onclick = () => { dirStack.push({cid: it.cid, name: it.name}); loadDirLevel(it.cid); return false; };
      row.appendChild(a);
      list.appendChild(row);
    }
  } catch (e) { msg.textContent = '请求失败: ' + e; }
}

function renderCrumbs() {
  const el = document.getElementById('dir-crumbs');
  el.innerHTML = '';
  dirStack.forEach((c, i) => {
    if (i > 0) el.appendChild(document.createTextNode(' / '));
    const a = document.createElement('a');
    a.href = '#';
    a.textContent = c.name;
    a.onclick = () => { dirStack = dirStack.slice(0, i + 1); loadDirLevel(c.cid); return false; };
    el.appendChild(a);
  });
}

function pickCurrent() {
  if (!dirSlot || dirStack.length === 0) return;
  const cur = dirStack[dirStack.length - 1];
  // path 去掉「根目录」前缀（根目录无意义，直接用「/」+ 层级名）
  const names = dirStack.map(c => c.name).slice(1);
  const path = '/' + names.join('/');
  const f = document.createElement('form');
  f.method = 'post';
  f.action = '/netdisk/p115/dir';
  for (const [k, v] of [['slot', dirSlot], ['cid', cur.cid], ['path', path]]) {
    const i = document.createElement('input');
    i.type = 'hidden'; i.name = k; i.value = v;
    f.appendChild(i);
  }
  document.body.appendChild(f);
  f.submit();
}

async function startQR() {
  clearInterval(pollTimer);
  const app = document.getElementById('app').value;
  const box = document.getElementById('qr-box');
  const st = document.getElementById('qr-status');
  st.textContent = '正在获取二维码…';
  box.style.display = 'block';
  try {
    const r = await fetch('/netdisk/p115/qr', {method:'POST', headers:{'Content-Type':'application/x-www-form-urlencoded'}, body:'app='+encodeURIComponent(app)});
    const j = await r.json();
    if (j.error) { st.textContent = '获取失败: ' + j.error; return; }
    currentUID = j.uid;
    document.getElementById('qr-img').src = j.qr_png;
    st.textContent = '请用 115 App 扫码，并在手机上确认';
    pollTimer = setInterval(pollStatus, 2000);
  } catch (e) {
    st.textContent = '请求失败: ' + e;
  }
}

async function pollStatus() {
  if (!currentUID) return;
  try {
    const r = await fetch('/netdisk/p115/qr/status?uid=' + encodeURIComponent(currentUID));
    const j = await r.json();
    const st = document.getElementById('qr-status');
    if (j.status === 'confirmed') {
      clearInterval(pollTimer);
      st.innerHTML = '<span class="ok">绑定成功，正在刷新…</span>';
      setTimeout(() => location.reload(), 800);
      return;
    }
    if (j.status === 'expired' || j.status === 'error') {
      clearInterval(pollTimer);
      st.textContent = j.message || '二维码已过期，请重新获取';
      return;
    }
    st.textContent = j.message || (j.status === 'scanned' ? '已扫描，请在手机上确认' : '等待扫码…');
  } catch (e) { /* 忽略单次轮询失败 */ }
}

async function checkP115() {
  const el = document.getElementById('check-result');
  el.textContent = '检测中…';
  try {
    const r = await fetch('/netdisk/p115/check', {method:'POST'});
    const j = await r.json();
    if (j.valid) {
      el.innerHTML = '<span class="ok">有效</span>';
      // 状态已恢复为 ok，刷新页面把状态行从「已失效」改回来
      setTimeout(() => location.reload(), 600);
    } else {
      el.innerHTML = '<span class="bad">无效：' + (j.message || j.error || '') + '</span>';
    }
  } catch (e) { el.textContent = '检测请求失败'; }
}
</script>`)
}

// 防止未使用告警（保留占位，避免 import 抖动）。
