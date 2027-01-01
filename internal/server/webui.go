// webui.go 嵌入版「暗夜机箱」前端基础层：
// - webui/layout.html 全局机架布局（分组侧栏 + 状态顶栏）
// - webui/pages/<name>.html 16 个页面的模板源（嵌入二进制）
// - /static/app.css、/static/app.js、/static/favicon.svg 静态资源（内嵌单二进制，无构建链）
package server

import (
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed webui
var webUIAssets embed.FS

var uiOverrideTpls = map[string]*template.Template{}

func init() {
	entries, err := webUIAssets.ReadDir("webui/pages")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".html")
		raw, rerr := webUIAssets.ReadFile("webui/pages/" + e.Name())
		if rerr != nil {
			panic(rerr)
		}
		t := template.Must(template.New("ui-" + name).Funcs(uiTemplateFuncs()).Parse(string(raw)))
		uiOverrideTpls[name] = t
	}
}

type shellData struct {
	Version      string
	VersionShort string
	Username     string
	PatrolText   string
	StatusClass  string // ok / warn / crit（对应 sq 灯与 sys-pill）
	StatusLabel  string
}

type layoutData struct {
	Title string
	Nav   string
	Body  template.HTML
	Shell shellData
}

var layoutTpl = template.Must(template.New("layout").Funcs(uiTemplateFuncs()).Parse(mustWebUIAsset("webui/layout.html")))

func mustWebUIAsset(path string) string {
	b, err := webUIAssets.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// s.render 使用 webui/pages/<name>.html 嵌入模板渲染页面并套入机架布局。
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, nav string, title string, data any) {
	t := uiOverrideTpls[name]
	if t == nil {
		http.Error(w, "template missing: "+name, http.StatusInternalServerError)
		return
	}
	var body strings.Builder
	if err := t.Execute(&body, data); err != nil {
		http.Error(w, fmt.Sprintf("模板渲染失败: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = layoutTpl.Execute(w, layoutData{Title: title, Nav: nav, Body: template.HTML(body.String()), Shell: s.buildShell(r)})
}

func (s *Server) buildShell(r *http.Request) shellData {
	ctx := r.Context()
	sh := shellData{Version: s.version, VersionShort: s.version, PatrolText: "无记录", StatusClass: "ok", StatusLabel: "SYS: OK"}
	if len(sh.Version) > 12 {
		sh.VersionShort = sh.Version[:12]
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" && s.auth != nil {
		if sess, ok := s.auth.Verify(ctx, c.Value); ok && sess.Username != "" {
			sh.Username = sess.Username
		}
	}
	if s.st != nil {
		if recs, err := s.st.LatestProbeRecords(ctx, 10); err == nil && len(recs) > 0 {
			sh.PatrolText = shortClock(recs[0].CreatedAt)
		}
		if alerts, err := s.st.ListAlertStates(ctx, ""); err == nil {
			warn := false
			for _, a := range alerts {
				if a.State != "open" {
					continue
				}
				if a.Level == "critical" {
					sh.StatusClass = "crit"
					sh.StatusLabel = "SYS: CRITICAL"
					warn = false
					break
				}
				if a.Level == "warning" {
					warn = true
				}
			}
			if sh.StatusClass == "ok" && warn {
				sh.StatusClass = "warn"
				sh.StatusLabel = "SYS: DEGRADED"
			}
		}
	}
	return sh
}

func shortClock(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "无记录"
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Local().Format("15:04:05")
	}
	if len(s) >= 19 {
		return s[11:19]
	}
	return s
}

// ---------- 模板辅助函数（ui 前缀避免与业务函数重名） ----------

func uiTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"uiZH":        uiZH,
		"uiBadge":     uiBadgeCls,
		"uiLamp":      uiLampCls,
		"uiSq":        uiSqCls,
		"uiWPct":      uiWidthPct,
		"uiBytes":     uiHumanBytes,
		"uiSizeText":  uiSizeText,
		"uiDateShort": uiDateShort,
		"uiPct2":      func(v float64) string { return fmt.Sprintf("%.2f%%", v) },
		"uiPct1":      func(v float64) string { return fmt.Sprintf("%.1f%%", v) },
		"uiJoin":      strings.Join,
		"uiTime":      localClock,
	}
}

func localClock(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "T", " ")
	if s == "" {
		return "—"
	}
	if len(s) >= 16 {
		return s[5:16]
	}
	return s
}

var uiZHMap = map[string]string{
	"ok": "正常", "fail": "失败", "failed": "失败", "timeout": "超时",
	"no_signal": "无信号源", "violated": "破坏", "pending": "待处理", "running": "执行中",
	"done": "完成", "rate_limited": "风控限流", "auth_invalid": "凭据失效", "skipped": "跳过",
	"parsing": "解析中", "matching": "匹配中", "moving": "移动中", "unmatched": "未识别",
	"suspended_network": "出网挂起", "missing": "缺失", "not_found": "未命中",
	"fetch_error": "取数失败", "write_error": "落盘失败", "unknown": "未知",
	"link_invalid": "直链失效", "resource_deleted": "资源已删", "open": "未恢复", "resolved": "已恢复",
	"degraded": "降级", "disabled": "已停用", "enabled": "已启用", "critical": "严重",
	"warning": "警告", "info": "提示",
}

func uiZH(v string) string {
	if zh, ok := uiZHMap[v]; ok {
		return zh
	}
	return v
}

func uiBadgeCls(v string) string {
	switch strings.TrimSpace(v) {
	case "ok", "done", "resolved", "正常", "成功", "已入库", "已启用":
		return "tl tl-ok"
	case "warning", "warn", "rate_limited", "unmatched", "suspended_network", "missing", "fetch_error", "write_error", "degraded", "link_invalid", "open", "降级", "警告", "未识别", "出网挂起", "缺失", "直链失效", "风控限流":
		return "tl tl-warn"
	case "not_found", "fail", "failed", "timeout", "violated", "critical", "resource_deleted", "auth_invalid", "失效", "失败", "严重", "破坏", "凭据失效", "资源已删", "直链失效?":
		return "tl tl-crit"
	case "running", "pending", "parsing", "matching", "moving", "执行中", "已识别", "已整理", "已刮削":
		return "tl tl-pri"
	default:
		return "tl tl-ns"
	}
}

func uiLampCls(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "ok", "done", "resolved", "pass":
		return "lamp ok"
	case "no_signal", "unknown", "", "pending", "未到期":
		return "lamp ns"
	case "warning", "warn", "degraded", "rate_limited", "link_invalid", "suspended_network":
		return "lamp warn"
	default:
		return "lamp crit"
	}
}

func uiSqCls(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "ok", "done", "resolved":
		return "sq ok"
	case "warning", "warn", "degraded", "link_invalid", "rate_limited":
		return "sq warn"
	case "no_signal", "unknown", "", "未到期":
		return "sq ns"
	default:
		return "sq crit"
	}
}

func uiWidthPct(v float64) template.CSS {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return template.CSS("width:" + strconv.FormatFloat(v, 'f', 1, 64) + "%")
}

func uiHumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ---------- 静态资源（公开可读，不含任何敏感信息） ----------

func handleStaticCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	_, _ = w.Write([]byte(mustWebUIAsset("webui/static/app.css")))
}

func handleStaticJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	_, _ = w.Write([]byte(mustWebUIAsset("webui/static/app.js")))
}

func handleStaticFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(mustWebUIAsset("webui/static/favicon.svg")))
}

// uiSizeText 把来源返回的纯数字字节串格式化为可读大小；已是 "18GB" 等文本的原样保留。
func uiSizeText(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n <= 0 {
		return t
	}
	return uiHumanBytes(n)
}

// uiDateShort 压缩带时间的 ISO 日期为 MM-DD（纯 YYYY-MM-DD 保持不变）。
func uiDateShort(raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) > 10 {
		return t[5:10]
	}
	return t
}
