// web.go 简易版前端：登录页、总览、搜盘、转存任务、健康、客户端接入、报告。
// 方案约束：SSR + 原生 JS，无前端框架与构建链（docs/tech/cross-cutting.md T-2.6）。
package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"pandanexus/internal/auth"
	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/onboard"
	"pandanexus/internal/report"
	"pandanexus/internal/search"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

const sessionCookie = "pn_session"

// ---------- 布局与共享资源 ----------

const layoutHead = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · PandaNexus</title>
<style>
  :root { color-scheme: light dark; }
  body { font-family: -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; margin: 0; padding: 0 24px 40px; line-height: 1.6; }
  main { max-width: 860px; margin: 0 auto; }
  header { display: flex; flex-wrap: wrap; align-items: baseline; gap: 14px; padding: 18px 0 10px; border-bottom: 1px solid rgba(127,127,127,.25); margin-bottom: 20px; }
  header h1 { margin: 0; font-size: 18px; }
  nav a { margin-right: 12px; font-size: 14px; color: inherit; text-decoration: none; opacity: .8; }
  nav a.cur { opacity: 1; font-weight: 600; text-decoration: underline; }
  .sub { opacity: .6; font-size: 13px; }
  table { border-collapse: collapse; width: 100%; font-size: 14px; }
  td, th { padding: 6px 8px 6px 0; border-bottom: 1px solid rgba(127,127,127,.2); text-align: left; vertical-align: top; }
  th { opacity: .6; font-weight: 600; }
  code { font-size: 12px; padding: 1px 5px; border-radius: 4px; background: rgba(127,127,127,.18); word-break: break-all; }
  a { color: inherit; }
  form.inline { display: inline; }
  input[type=text], input[type=password], input[type=url] { font: inherit; padding: 6px 8px; border: 1px solid rgba(127,127,127,.4); border-radius: 6px; background: transparent; color: inherit; }
  button { font: inherit; padding: 6px 14px; border: 1px solid rgba(127,127,127,.4); border-radius: 6px; background: rgba(127,127,127,.12); color: inherit; cursor: pointer; }
  .ok { color: #2e7d32; } .warn { color: #b26a00; } .bad { color: #c62828; }
  .card { border: 1px solid rgba(127,127,127,.25); border-radius: 10px; padding: 14px 16px; margin-bottom: 16px; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(190px, 1fr)); gap: 12px; }
  .big { font-size: 22px; font-weight: 600; }
  .err { color: #c62828; }
</style>
</head>
<body>
<main>
{{if .Nav}}<header>
  <h1>PandaNexus 中枢</h1>
  <nav>
    <a href="/" class="{{if eq .Nav "home"}}cur{{end}}">总览</a>
    <a href="/netdisk" class="{{if eq .Nav "netdisk"}}cur{{end}}">网盘</a>
    <a href="/search" class="{{if eq .Nav "search"}}cur{{end}}">搜盘</a>
    <a href="/sources" class="{{if eq .Nav "sources"}}cur{{end}}">来源状态</a>
    <a href="/history" class="{{if eq .Nav "history"}}cur{{end}}">历史</a>
    <a href="/transfers" class="{{if eq .Nav "transfers"}}cur{{end}}">转存</a>
    <a href="/organize" class="{{if eq .Nav "organize"}}cur{{end}}">整理</a>
    <a href="/proxy" class="{{if eq .Nav "proxy"}}cur{{end}}">出网</a>
    <a href="/metadata" class="{{if eq .Nav "metadata"}}cur{{end}}">刮削</a>
    <a href="/library" class="{{if eq .Nav "library"}}cur{{end}}">媒体库</a>
    <a href="/health" class="{{if eq .Nav "health"}}cur{{end}}">健康</a>
    <a href="/capacity" class="{{if eq .Nav "capacity"}}cur{{end}}">容量</a>
    <a href="/onboard" class="{{if eq .Nav "onboard"}}cur{{end}}">客户端接入</a>
    <a href="/reports" class="{{if eq .Nav "reports"}}cur{{end}}">报告</a>
    <a href="/snapshots" class="{{if eq .Nav "snapshots"}}cur{{end}}">快照</a>
  </nav>
  <form class="inline" method="post" action="/logout" style="margin-left:auto"><button>退出</button></form>
</header>{{end}}
{{.Body}}
</main>
</body>
</html>`

type layoutData struct {
	Title string
	Nav   string
	Body  template.HTML
}

type viewData struct {
	Title string
	Nav   string
	Data  any
}

var bodyTpls = map[string]*template.Template{}

func render(w http.ResponseWriter, name string, nav string, title string, data any) {
	t := bodyTpls[name]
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
	_ = layoutTpl.Execute(w, layoutData{Title: title, Nav: nav, Body: template.HTML(body.String())})
}

var layoutTpl = template.Must(template.New("layout").Parse(layoutHead))

func addPage(name, src string) {
	bodyTpls[name] = template.Must(template.New(name).Parse(src))
}

func init() {
	addPage("login", `{{if .Setup}}
<h1>首次设置</h1>
<p class="sub">尚无账号。创建唯一的登录账号（口令至少 8 位），之后所有中枢页面需登录访问。</p>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<div class="card">
<form method="post" action="/setup">
  <p>用户名 <input type="text" name="username" value="panda" required></p>
  <p>口令　 <input type="password" name="password" required minlength="8"></p>
  <button>创建账号</button>
</form>
</div>
{{else}}
<h1>登录</h1>
<p class="sub">PandaNexus 中枢</p>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<div class="card">
<form method="post" action="/login">
  <p>用户名 <input type="text" name="username" required autofocus></p>
  <p>口令　 <input type="password" name="password" required></p>
  <button>登录</button>
</form>
</div>
{{end}}`)

	addPage("home", `<div class="sub">v{{.Version}} · 运行 {{.Uptime}}</div>
<div class="grid" style="margin-top:14px">
  <div class="card"><div class="sub">转存任务</div><div class="big">{{.TransferCount}}</div><a href="/transfers" class="sub">查看</a></div>
  <div class="card"><div class="sub">未识别条目</div><div class="big">{{.Unmatched}}</div><div class="sub">BR-3 整理</div></div>
  <div class="card"><div class="sub">缺失元数据</div><div class="big">{{.MetaMissing}}</div><div class="sub">BR-4 刮削</div></div>
  <div class="card"><div class="sub">入库任务</div><div class="big">{{.IndexTasks}}</div><div class="sub">BR-5 入库</div></div>
</div>
<div class="card">
  <table>
    <tr><td>监听</td><td><code>{{.Addr}}</code>{{if .BaseURL}} · 对外 <code>{{.BaseURL}}</code>{{end}}</td></tr>
    <tr><td>数据目录</td><td><code>{{.DataDir}}</code></td></tr>
    <tr><td>媒体库根</td><td><code>{{.MediaRoot}}</code></td></tr>
    <tr><td>出网代理</td><td>{{if .HasProxy}}<span class="ok">已配置</span>{{else}}未配置{{end}}</td></tr>
    <tr><td>Emby</td><td>{{if .HasEmby}}<span class="ok">已配置</span>{{else}}未配置{{end}}</td></tr>
    <tr><td>TMDB</td><td>{{if .HasTMDB}}<span class="ok">已配置</span>{{else}}未配置{{end}}</td></tr>
    <tr><td>健康检查</td><td><a href="/api/v1/health">/api/v1/health</a></td></tr>
    <tr><td>脱敏配置</td><td><a href="/api/v1/config">/api/v1/config</a></td></tr>
  </table>
</div>
<p class="sub">中枢：搜盘 → 转存 → 整理 → 刮削 → .strm 入库 → Emby 302 播放；播放流量不经过中枢。</p>`)

	addPage("transfers", `<h1>转存任务</h1>
<p class="sub">全局单写 worker，串行执行；重复提交同一链接与目录不会新建任务（幂等）。</p>
{{if .NightWindow}}<div class="card"><p>{{if .Paused}}<span class="bad">夜间窗口 {{.NightWindow}}（当前窗口外，新任务暂停执行，到点自动开始）</span>{{else}}夜间窗口 {{.NightWindow}}（当前窗口内，正常执行）{{end}}</p></div>{{end}}
<div class="card">
<form method="post" action="/transfers">
  <p>分享链接 <input type="text" name="share_url" placeholder="https://..." style="width:60%" required></p>
  <p>任务类型 <select name="kind"><option value="share">分享转存（→115）</option><option value="crosspan">跨盘复制（夸克→115）</option></select></p>
  <p>目标目录 <input type="text" name="target_dir" value="{{.TargetDir}}" style="width:60%" required></p>
  <button>提交</button>
</form>
</div>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<div class="card">
{{if .Tasks}}
<table>
  <tr><th>#</th><th>类型</th><th>状态</th><th>链接</th><th>目标目录</th><th>尝试</th><th>耗时</th><th>失败原因</th><th></th></tr>
  {{range .Tasks}}
  <tr>
    <td>{{.ID}}</td><td>{{.Kind}}</td><td>{{.State}}</td>
    <td><code>{{.ShareURL}}</code></td><td>{{.TargetDir}}</td>
    <td>{{.Attempts}}</td><td>{{.ElapsedMS}}ms</td>
    <td>{{if .FailureReason}}<span class="bad">{{.FailureReason}}</span>{{else}}—{{end}}</td>
    <td>{{if or (eq .State "failed") (eq .State "rate_limited") (eq .State "auth_invalid")}}<form class="inline" method="post" action="/transfers/retry"><input type="hidden" name="id" value="{{.ID}}"><button>重试</button></form>{{end}}</td>
  </tr>
  {{if .Subtasks}}
  <tr><td></td><td colspan="8">
    <table style="margin:0">
      <tr><th>文件</th><th>大小</th><th>进度</th><th>状态</th><th>原因</th></tr>
      {{range .Subtasks}}<tr><td><code>{{.FilePath}}</code></td><td>{{.Size}}</td><td>{{.UploadedParts}}/{{.TotalParts}}</td><td>{{.State}}</td><td>{{if .Reason}}<span class="bad">{{.Reason}}</span>{{else}}—{{end}}</td></tr>{{end}}
    </table>
  </td></tr>
  {{end}}
  {{end}}
</table>
{{else}}<p class="sub">暂无任务。</p>{{end}}
</div>`)

	addPage("health", `<h1>健康与状态</h1>
<p class="sub">巡检探测、告警、不变量、通知通道与容量快照，数据来自库里最近记录。</p>
{{if .Msg}}<p class="ok">{{.Msg}}</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">通知通道（BR-7）</h3>
  {{if .Notify}}
  <table><tr><th>通道</th><th>启用</th><th>就绪</th><th>地址</th><th>目标会话 umo</th><th>Key 来源</th></tr>
  {{range .Notify}}<tr><td>{{.Name}}</td><td>{{if .Enabled}}<span class="ok">是</span>{{else}}否{{end}}</td><td>{{if .Ready}}<span class="ok">是</span>{{else}}<span class="warn">否</span>{{end}}</td><td><code>{{.BaseURL}}</code></td><td><code>{{.UMO}}</code></td><td>{{.KeySource}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">没有通知通道。</p>{{end}}
  <form class="inline" method="post" action="/notify/astrbot/key">
    <input type="text" name="api_key" placeholder="AstrBot Open API Key（scope=im）" size="30">
    <button>绑定 Key（存凭据库）</button>
  </form>
  <form class="inline" method="post" action="/notify/test"><button>发送测试消息</button></form>
  <p class="sub">AstrBot 通道用法：面板「API 密钥」建一把 scope=im 的 Key → 绑定到上面输入框 → 在 config.yaml 填 notifier.astrbot.umo（&lt;平台&gt;:&lt;会话ID&gt;）与 enabled=true → 重启中枢。</p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">应用单元（BR-7）</h3>
  {{if .Units}}
  <table><tr><th>名称</th><th>存活</th><th>功能</th><th>深探测</th><th>端口</th><th>最近探测</th><th>最近异常原因</th><th>首次失败/持续时长</th><th>无信号</th></tr>
  {{range .Units}}<tr><td>{{.Label}}{{if ne .Name .Label}} <span class="sub">{{.Name}}</span>{{end}}</td><td>{{if eq .Alive "ok"}}<span class="ok">{{.Alive}}</span>{{else if eq .Alive ""}}<span class="sub">—</span>{{else if eq .Alive "no_signal"}}<span class="warn">{{.Alive}}</span>{{else}}<span class="bad">{{.Alive}}</span>{{end}}</td><td>{{if eq .Function ""}}<span class="sub">—</span>{{else if eq .Function "ok"}}<span class="ok">{{.Function}}</span>{{else if eq .Function "no_signal"}}<span class="warn">{{.Function}}</span>{{else}}<span class="bad">{{.Function}}</span>{{end}}</td><td>{{if eq .Deep ""}}<span class="sub">—</span>{{else if eq .Deep "ok"}}<span class="ok">{{.Deep}}</span>{{else if eq .Deep "no_signal"}}<span class="warn">{{.Deep}}</span>{{else}}<span class="bad">{{.Deep}}</span>{{end}}</td><td><code>{{if .Port}}{{.Port}}{{else}}—{{end}}</code></td><td class="sub">{{if .LastProbeAt}}{{.LastProbeAt}}{{else}}—{{end}}</td><td>{{if .LastError}}{{.LastError}}{{else}}<span class="sub">—</span>{{end}}</td><td>{{if .FirstFailure}}{{.FirstFailure}}{{else}}<span class="sub">—</span>{{end}}</td><td>{{if .NoSignal}}<span class="warn">无信号</span>{{else}}<span class="sub">—</span>{{end}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">暂无应用单元。</p>{{end}}
  <p class="sub">结构化数据：<a href="/api/v1/health/units">/api/v1/health/units</a></p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">最近探测</h3>
  {{if .Probes}}
  <table><tr><th>目标</th><th>类型</th><th>结果</th><th>耗时</th><th>详情</th><th>时间</th></tr>
  {{range .Probes}}<tr><td>{{.Target}}</td><td>{{.Kind}}</td><td>{{if eq .Result "ok"}}<span class="ok">{{.Result}}</span>{{else}}<span class="bad">{{.Result}}</span>{{end}}</td><td>{{.ElapsedMS}}ms</td><td>{{.Detail}}</td><td class="sub">{{.CreatedAt}}</td></tr>{{end}}
  </table>{{else}}<p class="sub">暂无探测记录。</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">告警</h3>
  {{if .Alerts}}
  <table><tr><th>级别</th><th>状态</th><th>标题</th><th>首次</th><th>恢复</th></tr>
  {{range .Alerts}}<tr><td>{{.Level}}</td><td>{{if eq .State "open"}}<span class="bad">{{.State}}</span>{{else}}<span class="ok">{{.State}}</span>{{end}}</td><td>{{.Title}}{{if .Detail}} <span class="sub">{{.Detail}}</span>{{end}}</td><td class="sub">{{.FirstSeenAt}}</td><td class="sub">{{.ResolvedAt}}</td></tr>{{end}}
  </table>{{else}}<p class="sub">暂无告警。</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">不变量（BR-8）</h3>
  {{if .Invariants}}
  <table><tr><th>不变量</th><th>判定</th><th>字段</th><th>值</th><th>时间</th></tr>
  {{range .Invariants}}<tr><td>{{.Invariant}}</td><td>{{if eq .Verdict "ok"}}<span class="ok">{{.Verdict}}</span>{{else if eq .Verdict "violated"}}<span class="bad">{{.Verdict}}</span>{{else}}<span class="warn">{{.Verdict}}</span>{{end}}</td><td>{{.FieldPath}}</td><td>{{.Value}}</td><td class="sub">{{.ReadAt}}</td></tr>{{end}}
  </table>{{else}}<p class="sub">暂无巡检记录。</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">容量（BR-9）</h3>
  {{if .Capacity}}
  <table><tr><th>目标</th><th>已用</th><th>总量</th><th>剩余</th><th>来源</th><th>信号</th><th>采集</th></tr>
  {{range .Capacity}}{{if .NoSignal}}<tr><td>{{.Label}}</td><td colspan="3"><span class="warn">无信号源</span>{{if .Detail}} <span class="sub">{{.Detail}}</span>{{end}}</td><td><code>{{if .Source}}{{.Source}}{{else}}—{{end}}</code></td><td><span class="warn">无信号源</span></td><td class="sub">{{if .CapturedAtLocal}}{{.CapturedAtLocal}}{{else}}—{{end}}</td></tr>{{else}}<tr><td>{{.Label}}</td><td>{{.UsedHuman}}</td><td>{{.TotalHuman}}</td><td>{{.FreeHuman}}</td><td><code>{{if .Source}}{{.Source}}{{else}}—{{end}}</code></td><td><span class="ok">{{.Signal}}</span></td><td class="sub">{{if .CapturedAtLocal}}{{.CapturedAtLocal}}{{else}}—{{end}}</td></tr>{{end}}{{end}}
  </table>{{else}}<p class="sub">暂无容量快照。</p>{{end}}
  <p class="sub">详情页：<a href="/capacity">/capacity</a> · 结构化数据：<a href="/api/v1/capacity">/api/v1/capacity</a></p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">暴露面（BR-10.5）</h3>
  {{if .Exposures}}
  <table><tr><th>服务</th><th>地址</th><th>对外</th><th>认证</th><th>风险</th></tr>
  {{range .Exposures}}<tr><td>{{.Service}}</td><td><code>{{.Addr}}</code></td><td>{{if .PublicVisible}}<span class="warn">是</span>{{else}}否{{end}}</td><td>{{.AuthState}}</td><td>{{.RiskLevel}}</td></tr>{{end}}
  </table>
  {{if .ExposureProbe}}<p class="sub">暴露面自动探活（BR-10.5，写入 BR-7 探测记录）：{{.ExposureProbe.Result}} · {{.ExposureProbe.Detail}} · {{.ExposureProbe.CreatedAt}}</p>{{else}}<p class="sub">暴露面自动探活：尚未执行。</p>{{end}}
  {{else}}<p class="sub">暂无暴露面清单（启动时自动写入）。</p>{{end}}
</div>`)

	addPage("onboard", `<h1>客户端接入</h1>
<p class="sub">所有客户端优先接推荐地址（走中枢入口 /emby，原样透传 302，不覆盖 Emby 认证）；播放流量不经过中枢。</p>
<div class="card" style="text-align:center">
  {{if .Info.QRPayload}}
  {{if .QRDataURI}}<img src="{{.QRDataURI}}" alt="二维码" width="180" height="180" style="background:#fff;padding:6px;border-radius:8px">{{end}}
  {{end}}
  <div class="sub">推荐接入地址（公网入口）</div>
  <div class="big" style="word-break:break-all">{{.Info.RecommendedBaseURL}}</div>
  <div class="sub" style="margin-top:8px">局域网：<code>{{.Info.LANURL}}</code></div>
  <div class="sub">家外：<code>{{.Info.WanURL}}</code></div>
  <div class="sub">二维码内容：<code>{{.Info.QRPayload}}</code></div>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">与原生地址的差异</h3>
  <p class="sub" style="margin:0 0 6px">{{.Info.DiffNote}}</p>
  <p class="sub" style="margin:0">原生 Emby（不对外推荐）：<code>{{.Info.NativeEmbyURL}}</code></p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">认证方式</h3>
  <p class="sub" style="margin:0">{{.Info.AuthNote}}</p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">地址硬要求</h3>
  <ul class="sub" style="margin:0;padding-left:18px">{{range .Info.CommonNotes}}<li>{{.}}</li>{{end}}</ul>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">各设备步骤</h3>
  {{range .Info.Profiles}}
  <p><strong>{{.Device}} · {{.Client}}</strong>{{if .Note}} <span class="sub">{{.Note}}</span>{{end}}</p>
  <ol class="sub">{{range .Steps}}<li>{{.}}</li>{{end}}</ol>
  {{end}}
  <h3 style="margin:12px 0 8px;font-size:15px">客户端矩阵</h3>
  <table>{{range $i, $row := .Info.Matrix}}{{if eq $i 0}}<tr>{{range $row}}<th>{{.}}</th>{{end}}</tr>{{else}}<tr>{{range $row}}<td>{{.}}</td>{{end}}</tr>{{end}}{{end}}</table>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">可复制配置</h3>
  <pre style="margin:0;font-size:12px;white-space:pre-wrap">{{.Snippet}}</pre>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">5 分钟自测清单</h3>
  <ol class="sub" style="margin:0;padding-left:18px">{{range .Info.Checklist}}<li>{{.}}</li>{{end}}</ol>
</div>`)

	addPage("reports", `<h1>报告</h1>
<p class="sub">按日健康摘要与巡检报告（BR-11）。</p>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">按日 / 按服务回看</h3>
  <form method="get" action="/reports">
    日期 <input type="text" name="day" value="{{.Day}}" placeholder="YYYYMMDD" size="10">
    服务 <input type="text" name="service" value="{{.Service}}" placeholder="如 central / tmdb" size="14">
    <button>回看</button>
  </form>
  {{if .LookupErr}}<p class="bad">{{.LookupErr}}</p>{{end}}
  {{if .Lines}}
  <table><tr><th>轮次</th><th>时间</th><th>服务</th><th>类型</th><th>结果</th><th>耗时</th><th>详情</th><th>原始返回</th></tr>
  {{range .Lines}}<tr><td class="sub">{{.RoundID}}</td><td class="sub">{{.TS}}</td><td>{{.Target}}</td><td class="sub">{{.Kind}}</td><td>{{if eq .Result "ok"}}<span class="ok">ok</span>{{else}}<span class="bad">{{.Result}}</span>{{end}}</td><td>{{.ElapsedMS}}ms</td><td>{{.Detail}}</td><td><code>{{.Raw}}</code></td></tr>{{end}}
  </table>{{else if not .LookupErr}}<p class="sub">{{if .Day}}该日无记录（或未指定服务）。{{else}}输入日期后查看当日巡检记录。{{end}}</p>{{end}}
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">导出健康摘要</h3>
  <form method="get" action="/reports/export">
    从 <input type="text" name="from" value="{{.From}}" placeholder="YYYYMMDD" size="10">
    到 <input type="text" name="to" value="{{.To}}" placeholder="YYYYMMDD" size="10">
    服务 <input type="text" name="service" value="" placeholder="可选" size="14">
    <select name="format"><option value="md">Markdown</option><option value="json">JSON</option></select>
    <button>导出</button>
  </form>
  <p class="sub">API 回看：GET /api/v1/reports/day?day=YYYYMMDD&amp;service=...；导出：GET /api/v1/reports/export?from=...&amp;to=...&amp;format=json|md&amp;service=...</p>
</div>
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">最近报告</h3>
  {{if .Reports}}
  <table><tr><th>ID</th><th>开始时间</th><th>耗时</th><th>结果</th><th>摘要</th></tr>
  {{range .Reports}}<tr><td>{{.ID}}</td><td class="sub">{{.StartedAt}}</td><td>{{.ElapsedMS}}ms</td><td>{{if .OK}}<span class="ok">ok</span>{{else}}<span class="bad">failed</span>{{end}}</td><td><code>{{.SummaryJSON}}</code></td></tr>{{end}}
  </table>{{else}}<p class="sub">暂无报告。</p>{{end}}
</div>`)
}

// ---------- 登录 / 会话 ----------

type loginView struct {
	Setup bool
	Err   string
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.currentSession(r) != "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	render(w, "login", "", "登录", loginView{Setup: !s.auth.HasAccount(r.Context())})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.auth.HasAccount(r.Context()) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	if err := s.auth.CreateAccount(r.Context(), username, password); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		render(w, "login", "", "首次设置", loginView{Setup: true, Err: err.Error()})
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	ip := s.clientIP(r)
	token, err := s.auth.Authenticate(r.Context(), username, password, ip, r.UserAgent())
	if err != nil {
		msg := "用户名或密码错误"
		if errors.Is(err, auth.ErrTooManyAttempts) {
			msg = "登录失败次数过多，请稍后再试"
		}
		w.WriteHeader(http.StatusUnauthorized)
		render(w, "login", "", "登录", loginView{Err: msg})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.auth.Logout(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) currentSession(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	if _, ok := s.auth.Verify(r.Context(), c.Value); !ok {
		return ""
	}
	return c.Value
}

// withAuth 保护页面与 API：未登录的页面跳登录，API 返回 401。
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.currentSession(r) == "" {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// clientIP 按 BR-5 可信代理口径解析客户端 IP：仅当直连对端命中白名单时才采信
// X-Forwarded-For（从右向左跳过可信代理跳），否则直接返回 RemoteAddr 的 IP。
// 这里使用默认回环白名单以保持无 Server 上下文的兼容；请求路径请用 s.clientIP(r)
// 以采信配置里的 playback.trusted_proxies。
func clientIP(r *http.Request) string {
	return forwardedClientIP(r, config.DefaultTrustedProxies())
}

// clientIP 返回本次请求的真实客户端 IP（与 gateway 重建头 / playback.trusted_proxies 口径一致）。
func (s *Server) clientIP(r *http.Request) string {
	return forwardedClientIP(r, s.cfg.Playback.TrustedProxies)
}

// ---------- 页面 ----------

type homeView struct {
	Version       string
	Uptime        string
	Addr          string
	BaseURL       string
	DataDir       string
	MediaRoot     string
	HasProxy      bool
	HasEmby       bool
	HasTMDB       bool
	TransferCount int
	Unmatched     int
	MetaMissing   int
	IndexTasks    int
}

func (s *Server) handleHomePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	red := s.cfg.Redacted()
	v := homeView{
		Version: s.version, Uptime: time.Since(s.started).Round(time.Second).String(),
		Addr: s.cfg.Server.Addr, BaseURL: s.cfg.Server.BaseURL,
		DataDir: s.cfg.Data.Dir, MediaRoot: s.cfg.Media.Root,
		HasProxy: red.Proxy.URL != "", HasEmby: red.Emby.BaseURL != "", HasTMDB: red.TMDB.APIKey != "",
	}
	if s.st != nil {
		v.TransferCount, _ = s.st.CountTransferTasks(r.Context())
		v.Unmatched, _ = s.st.CountUnmatchedItems(r.Context())
		v.MetaMissing, _ = s.st.CountMetadataMissing(r.Context())
		v.IndexTasks, _ = s.st.CountLibraryIndexTasks(r.Context())
	}
	render(w, "home", "home", "总览", v)
}

type transfersView struct {
	Tasks       []transferTaskView
	TargetDir   string
	Err         string
	NightWindow string // 非空表示启用了夜间窗口（如 "02:00-07:00"）
	Paused      bool   // 当前处于窗口外，worker 暂停启动新任务
}

type transferTaskView struct {
	ID            int64
	Kind          string
	State         string
	ShareURL      string
	TargetDir     string
	FailureReason string
	Attempts      int
	ElapsedMS     int64
	Subtasks      []transferSubtaskView
}

type transferSubtaskView struct {
	FilePath      string
	Size          int64
	State         string
	UploadedParts int
	TotalParts    int
	Reason        string
}

func (s *Server) handleTransfersPage(w http.ResponseWriter, r *http.Request) {
	v := transfersView{TargetDir: "/pandanexus-transfer"}
	if s.transfer != nil {
		if nw := s.transfer.NightWindow(); nw.Enabled {
			v.NightWindow = nw.String()
			v.Paused = !s.transfer.InNightWindow()
		}
	}
	if s.st != nil {
		if tasks, err := s.st.ListTransferTasks(r.Context(), 100); err == nil {
			for _, t := range tasks {
				tv := transferTaskView{
					ID: t.ID, Kind: t.Kind, State: t.State, ShareURL: t.ShareURL,
					TargetDir: t.TargetDir, FailureReason: t.FailureReason,
					Attempts: t.Attempts, ElapsedMS: t.ElapsedMS,
				}
				if subs, serr := s.st.ListTransferSubtasks(r.Context(), t.ID); serr == nil {
					for _, sub := range subs {
						tv.Subtasks = append(tv.Subtasks, transferSubtaskView{
							FilePath: sub.FilePath, Size: sub.Size, State: sub.State,
							UploadedParts: sub.UploadedParts, TotalParts: sub.TotalParts, Reason: sub.Reason,
						})
					}
				}
				v.Tasks = append(v.Tasks, tv)
			}
		}
	}
	render(w, "transfers", "transfers", "转存", v)
}

func (s *Server) handleTransferSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	shareURL := strings.TrimSpace(r.FormValue("share_url"))
	targetDir := strings.TrimSpace(r.FormValue("target_dir"))
	if targetDir == "" {
		targetDir = "/pandanexus-transfer"
	}
	if _, _, err := s.transfer.Submit(r.Context(), shareURL, targetDir, r.FormValue("kind")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		render(w, "transfers", "transfers", "转存", transfersView{TargetDir: targetDir, Err: err.Error()})
		return
	}
	http.Redirect(w, r, "/transfers", http.StatusSeeOther)
}

func (s *Server) handleTransferRetry(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	var id int64
	_, _ = fmt.Sscanf(r.FormValue("id"), "%d", &id)
	if id > 0 {
		_ = s.transfer.Retry(r.Context(), id)
	}
	http.Redirect(w, r, "/transfers", http.StatusSeeOther)
}

type healthView struct {
	Msg           string
	Err           string
	Notify        []notifyChannelJSON
	Units         []HealthUnitJSON
	Probes        probeRow
	Alerts        []alertRow
	Invariants    []invRow
	Capacity      []capRow
	Exposures     []expoRow
	ExposureProbe *probeItem
}

type probeRow = []probeItem
type probeItem = struct {
	Target, Kind, Result, Detail, CreatedAt string
	ElapsedMS                               int64
}

type alertRow = alertItem
type alertItem = struct {
	Level, State, Title, Detail, FirstSeenAt, ResolvedAt string
}

type invRow = invItem
type invItem = struct {
	Invariant, Verdict, FieldPath, Value, ReadAt string
}

type capRow = capItem
type capItem = CapacityJSON

type expoRow = expoItem
type expoItem = struct {
	Service, Addr, AuthState, RiskLevel string
	PublicVisible                       bool
}

func (s *Server) handleHealthPage(w http.ResponseWriter, r *http.Request) {
	v := healthView{Msg: r.URL.Query().Get("msg"), Err: r.URL.Query().Get("err")}
	v.Notify = s.notifyChannels(r.Context())
	v.Units = s.healthUnits(r.Context())
	if s.st != nil {
		ctx := r.Context()
		if recs, err := s.st.LatestProbeRecords(ctx, 60); err == nil {
			for _, p := range recs {
				v.Probes = append(v.Probes, probeItem{Target: p.Target, Kind: p.Kind, Result: p.Result, Detail: p.Detail, CreatedAt: p.CreatedAt, ElapsedMS: p.ElapsedMS})
				if p.Target == "exposure" && v.ExposureProbe == nil {
					item := probeItem{Target: p.Target, Kind: p.Kind, Result: p.Result, Detail: p.Detail, CreatedAt: p.CreatedAt, ElapsedMS: p.ElapsedMS}
					v.ExposureProbe = &item
				}
			}
		}
		if as, err := s.st.ListAlertStates(ctx, ""); err == nil {
			for _, a := range as {
				v.Alerts = append(v.Alerts, alertItem{Level: a.Level, State: a.State, Title: a.Title, Detail: a.Detail, FirstSeenAt: a.FirstSeenAt, ResolvedAt: a.ResolvedAt})
			}
		}
		if cs, err := s.st.LatestInvariantChecks(ctx, ""); err == nil {
			for _, c := range cs {
				v.Invariants = append(v.Invariants, invItem{Invariant: c.Invariant, Verdict: c.Verdict, FieldPath: c.FieldPath, Value: c.Value, ReadAt: c.ReadAt})
			}
		}
		v.Capacity = s.capacityViews(ctx)
		if ex, err := s.st.ListExposureItems(ctx); err == nil {
			for _, e := range ex {
				v.Exposures = append(v.Exposures, expoItem{Service: e.Service, Addr: e.Addr, AuthState: e.AuthState, RiskLevel: e.RiskLevel, PublicVisible: e.PublicVisible})
			}
		}
	}
	render(w, "health", "health", "健康", v)
}

type onboardView struct {
	Info      onboard.Info
	Snippet   string
	QRDataURI template.URL
}

func (s *Server) handleOnboardPage(w http.ResponseWriter, r *http.Request) {
	info := s.onboard
	v := onboardView{Info: info, Snippet: info.Snippet()}
	if png, err := qrcode.Encode(info.QRPayload, qrcode.Medium, 256); err == nil {
		v.QRDataURI = template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png))
	}
	render(w, "onboard", "onboard", "客户端接入", v)
}

type reportsView struct {
	Reports   []reportRow
	From      string
	To        string
	Day       string
	Service   string
	Lines     []report.RawLine
	LookupErr string
}

type reportRow = reportItem
type reportItem = struct {
	ID, StartedAt, SummaryJSON string
	ElapsedMS                  int64
	OK                         bool
}

func (s *Server) handleReportsPage(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	day := strings.TrimSpace(r.URL.Query().Get("day"))
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	v := reportsView{From: now.AddDate(0, 0, -7).Format("20060102"), To: now.Format("20060102"), Day: day, Service: service}
	if day != "" && s.report != nil {
		lines, err := s.report.ReadDay(day, service)
		switch {
		case err != nil && !errors.Is(err, os.ErrNotExist):
			v.LookupErr = err.Error()
		case err == nil:
			v.Lines = lines
		}
	}
	if s.st != nil {
		if reps, err := s.st.ListReports(r.Context(), 30); err == nil {
			for _, rep := range reps {
				v.Reports = append(v.Reports, reportItem{ID: rep.ID, StartedAt: rep.StartedAt, SummaryJSON: rep.SummaryJSON, ElapsedMS: rep.ElapsedMS, OK: rep.OK})
			}
		}
	}
	render(w, "reports", "reports", "报告", v)
}

func (s *Server) handleReportExport(w http.ResponseWriter, r *http.Request) {
	from := strings.TrimSpace(r.URL.Query().Get("from"))
	to := strings.TrimSpace(r.URL.Query().Get("to"))
	format := strings.TrimSpace(r.URL.Query().Get("format"))
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	if from == "" || to == "" {
		http.Error(w, "缺少 from/to（YYYYMMDD）", http.StatusBadRequest)
		return
	}
	b, err := s.report.Export(from, to, format, service)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ct := "text/markdown; charset=utf-8"
	if strings.EqualFold(format, "json") {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	_, _ = w.Write(b)
}

// handleAPIReportDay 返回指定日期（可按服务过滤）的巡检原始记录（BR-11.2）。
func (s *Server) handleAPIReportDay(w http.ResponseWriter, r *http.Request) {
	day := strings.TrimSpace(r.URL.Query().Get("day"))
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	if day == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 day（YYYYMMDD）"})
		return
	}
	lines, err := s.report.ReadDay(day, service)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if lines == nil {
		lines = []report.RawLine{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "day": day, "service": service, "items": lines,
	})
}

// handleAPIReportExport 导出指定时间段健康摘要（BR-11.3，JSON/Markdown，同 CLI 共用 Export）。
func (s *Server) handleAPIReportExport(w http.ResponseWriter, r *http.Request) {
	from := strings.TrimSpace(r.URL.Query().Get("from"))
	to := strings.TrimSpace(r.URL.Query().Get("to"))
	format := strings.TrimSpace(r.URL.Query().Get("format"))
	if format == "" {
		format = "json"
	}
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	if from == "" || to == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 from/to（YYYYMMDD）"})
		return
	}
	b, err := s.report.Export(from, to, format, service)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ct := "text/markdown; charset=utf-8"
	if strings.HasPrefix(strings.ToLower(format), "json") {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	_, _ = w.Write(b)
}

// ---------- /emby 透传（BR-10.3：入口层不覆盖 Emby 认证） ----------

func (s *Server) handleEmbyProxy(w http.ResponseWriter, r *http.Request) {
	base := strings.TrimSpace(s.cfg.Emby.BaseURL)
	if base == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "未配置 emby.base_url"})
		return
	}
	u, err := url.Parse(base)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "emby.base_url 非法"})
		return
	}
	// 直接播放拉流：命中已入库条目 → 302 到换链端点，客户端自己直连 115 CDN，
	// 播放载荷既不经过中枢也不经过 Emby（Emby 4.10 对 http .strm 是代理而不是 302，见 br-05 §1）。
	p := strings.TrimPrefix(r.URL.Path, "/emby")
	if p == "" {
		p = "/"
	}
	if s.tryEmbyDirectPlay(w, r, p) {
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	orig := proxy.Director
	proxy.Director = func(req *http.Request) {
		orig(req)
		req.URL.Path = strings.TrimPrefix(req.URL.Path, "/emby")
		if req.URL.Path == "" {
			req.URL.Path = "/"
		}
	}
	proxy.ServeHTTP(w, r)
}

// ---------- 依赖注入 ----------

// Deps 是可选的服务依赖（serve 装配；测试可为空）。
type Deps struct {
	Auth     *auth.Service
	Search   *search.Aggregator
	Transfer *transfer.Service
	Report   *report.Service
	Onboard  onboard.Info
}

// prepareWeb 在路由注册前准备好前端所需的服务。
func (s *Server) prepareWeb() {
	if s.auth == nil {
		s.auth = auth.NewService(s.st, auth.Config{})
	}
	if s.report == nil {
		rawRet, sumRet, maxBytes := s.cfg.Report.RetentionDurations()
		s.report = report.NewService(s.st, report.Config{
			Dir: s.cfg.Data.Dir, RawRetention: rawRet, SumRetention: sumRet, MaxBytes: maxBytes,
		})
	}
	if s.cred == nil && s.st != nil {
		if kr, err := transfer.LoadOrCreateKeyring(filepath.Join(s.cfg.Data.Dir, "keyring")); err == nil {
			s.cred = transfer.NewCredStore(kr, s.st)
		}
	}
	if s.p115 == nil {
		s.p115 = netdisk.NewP115()
	}
	if s.library == nil && s.st != nil && s.cred != nil {
		cookieFn := func(ctx context.Context) (string, error) {
			return s.cred.GetCookie(ctx, "p115")
		}
		prov := linkprovider.NewP115Provider(s.p115, cookieFn, s.cfg.Playback.DefaultUA)
		if svc, lerr := library.NewService(s.st, prov, library.Config{
			Root:             s.cfg.Media.Root,
			PlayBaseURL:      s.cfg.PlayBaseURL(),
			DefaultUA:        s.cfg.Playback.DefaultUA,
			DisableWriteback: s.cfg.Playback.DisableWriteback,
		}); lerr == nil {
			s.library = svc
		}
	}
	if s.qrPending == nil {
		s.qrPending = map[string]pendingQR{}
	}
	if s.transfer == nil {
		var p115Adapter transfer.P115
		if s.p115 != nil {
			p115Adapter = transfer.NewP115Adapter(s.p115, s.cred)
		}
		quark := transfer.NewQuarkAdapter(s.cred, s.cfg.Transfer.QuarkTempDir)
		tcfg := transfer.FromConfig(s.cfg.Transfer, s.cfg.Netdisk)
		// BR-7.5 静默故障：注入共享告警管理器（惰性取 s.alerts，prepareNotifiers 尚未执行也安全）。
		tcfg.Alerter = s.alertSink()
		// BR-1 云下载目录：app_setting（/netdisk 页面选择的 netdisk.p115.dir.download）优先，config 兜底。
		if ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second); cancel != nil {
			tcfg.P115OrganizeCID = s.p115DownloadCID(ctx)
			cancel()
		}
		// BR-3 主触发：转存完成事件 → 整理扫描（prepareWeb 时 s.organize 可能尚未构造，调用时再取）。
		tcfg.OnCompleted = func(ctx context.Context, t store.TransferTask) {
			if o := s.Organize(); o != nil {
				o.TriggerScan()
			}
		}
		s.transfer = transfer.NewService(s.st, p115Adapter, quark, transfer.NewHTTPDownloader(http.DefaultClient), s.cred, tcfg)
	}
	if s.agg == nil {
		// BR-1：从配置的来源清单 + 已采纳的上游来源构建可插拔来源表（BuildSources 合并前为契约桩）。
		specs := SearchSpecs(s.cfg)
		if s.st != nil {
			specs = s.mergedSearchSpecs(context.Background())
		}
		sources := search.BuildSources(specs, s.outboundClient(15*time.Second))
		s.agg = search.New(s.st, sources, search.Config{
			PerSourceTimeout: time.Duration(s.cfg.Search.TimeoutSec) * time.Second,
		})
	}
	if s.onboard.RecommendedBaseURL == "" {
		entry := s.cfg.Server.EntryBaseURL()
		lan := s.cfg.Server.LanBase()
		wan := s.cfg.Server.WanBase()
		native := strings.TrimRight(s.cfg.Emby.BaseURL, "/")
		if native == "" {
			native = "http://127.0.0.1:8096"
		}
		s.onboard = onboard.Build(entry, lan, wan, native)
	}
}

// SeedExposures 在启动时写入默认暴露面清单（BR-10.5，幂等）。
//
// 入口地址取真实对外监听：优先 gateway.addr（线上 0.0.0.0:8080，由 gateway 进程监听），
// 留空时回退 server.addr（未拆分 gateway 的单进程场景）。不能用 server.addr 取入口端口：
// 线上 server.addr=127.0.0.1:8081 是中枢内部监听，不是入口。
func (s *Server) SeedExposures(ctx context.Context) error {
	sshAddr := strings.TrimSpace(s.cfg.Exposure.SSHAddr)
	if sshAddr == "" {
		sshAddr = "22"
	}
	items := auth.DefaultExposures(s.entryListenAddr(), s.embyNativeAddr(), sshAddr)
	if s.cfg.Exposure.SSHPublic {
		for i := range items {
			if items[i].Service == "ssh" {
				items[i].PublicVisible = true
				items[i].RiskLevel = "high"
			}
		}
	}
	return s.auth.SeedExposures(ctx, items)
}
