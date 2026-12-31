// proxy_web.go BR-7 出网管理 SSR 页面（/proxy）与表单处理。
package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"pandanexus/internal/proxy"
	"pandanexus/internal/store"
)

func init() {
	addPage("proxy", `<h1>出网与节点</h1>
<p class="sub">中枢经本地代理口出网；节点由 mihomo 管理。这里做<b>目标站可达性</b>探活（不是测延迟）——延迟好不等于目标站可达。不可达时可自动换节点自愈。</p>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
{{if .Msg}}<p class="ok">{{.Msg}}</p>{{end}}

{{if .Enabled}}
<div class="grid" style="margin-top:14px">
  <div class="card"><div class="sub">当前节点</div><div class="big" style="font-size:16px">{{.Status.Current}}</div><div class="sub">管理组 {{.Status.Managed}}</div></div>
  <div class="card"><div class="sub">目标站可达性</div><div class="big" style="font-size:16px">{{if .Status.Probe.OK}}<span class="ok">可达</span>{{else}}<span class="bad">不可达</span>{{end}}</div><div class="sub">{{.Status.Probe.Detail}} · {{.Status.Probe.LatencyMS}}ms</div></div>
  <div class="card"><div class="sub">内核版本</div><div class="big" style="font-size:16px">{{.Status.Version}}</div><div class="sub">mode {{.Status.Mode}}</div></div>
  <div class="card"><div class="sub">订阅 provider</div><div class="big">{{len .Status.Providers}}</div><div class="sub">个</div></div>
</div>

<div class="card">
  <form class="inline" method="post" action="/proxy/probe"><button>立即探活</button></form>
  <form class="inline" method="post" action="/proxy/recover"><button>触发自愈（换节点）</button></form>
  <form class="inline" method="post" action="/proxy/refresh"><button>刷新订阅</button></form>
  <span class="sub"> 探活按「目标站真实请求」判定；自愈会依次切换候选节点直到目标站可达。</span>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">节点组</h3>
  {{if .Status.Groups}}
  <table><tr><th>组</th><th>类型</th><th>当前</th><th>成员数</th></tr>
  {{range .Status.Groups}}<tr><td>{{.Name}}</td><td>{{.Info.Type}}</td><td>{{.Info.Now}}</td><td>{{len .Info.All}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">没有读到节点组。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">手动切换节点</h3>
  <form class="inline" method="post" action="/proxy/switch">
    <input type="text" name="group" value="{{.Status.Managed}}" size="12" placeholder="组名">
    <input type="text" name="node" placeholder="节点名（精确匹配）" size="28">
    <button>切换并探活</button>
  </form>
  <p class="sub">节点名需与 mihomo 中完全一致（如「【极速晚高峰2】香港01×2」）。订阅自带的说明项不是真节点，切换会报错。</p>
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">节点健康（最近探活）</h3>
  {{if .Nodes}}
  <table><tr><th>节点</th><th>组</th><th>可用</th><th>耗时</th><th>检查时间</th><th>详情</th></tr>
  {{range .Nodes}}<tr><td>{{.Name}}</td><td>{{.Group}}</td><td>{{if .Alive}}<span class="ok">是</span>{{else}}<span class="bad">否</span>{{end}}</td><td>{{.LatencyMS}}ms</td><td class="sub">{{.LastCheck}}</td><td class="sub">{{.Detail}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">还没有探活记录。</p>{{end}}
</div>

<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">切换记录</h3>
  {{if .Switches}}
  <table><tr><th>组</th><th>从</th><th>到</th><th>原因</th><th>时间</th></tr>
  {{range .Switches}}<tr><td>{{.Group}}</td><td>{{.FromNode}}</td><td>{{.ToNode}}</td><td class="sub">{{.Reason}}</td><td class="sub">{{.CreatedAt}}</td></tr>{{end}}
  </table>
  {{else}}<p class="sub">还没有切换记录。</p>{{end}}
</div>
{{else}}
<div class="card"><p class="sub">出网管理未启用：config.yaml 里配 <code>proxy.controller</code>（mihomo 控制口）后重启中枢。</p></div>
{{end}}`)
}

// proxyView 是 /proxy 页面的视图数据。
type proxyView struct {
	Msg      string
	Err      string
	Enabled  bool
	Status   proxy.Status
	Nodes    []proxyNodeJSON
	Switches []proxySwitchJSON
}

// proxyViewFor 构造页面视图。
func (s *Server) proxyViewFor(r *http.Request) proxyView {
	ctx := r.Context()
	q := r.URL.Query()
	v := proxyView{Msg: q.Get("msg"), Err: q.Get("err")}
	if s.proxyMgr == nil {
		return v
	}
	v.Enabled = true
	st, err := s.proxyMgr.Status(ctx)
	if err != nil {
		v.Err = "读取出网状态失败: " + err.Error()
	} else {
		v.Status = st
	}
	if s.st != nil {
		if rows, rerr := s.st.ListProxyNodeStates(ctx, 50); rerr == nil {
			for _, n := range rows {
				v.Nodes = append(v.Nodes, proxyNodeJSON{
					Name: n.Name, Group: n.GroupName, Alive: n.Alive,
					LatencyMS: n.LatencyMS, LastCheck: n.LastCheck, Detail: n.Detail,
				})
			}
		}
		if rows, rerr := s.st.ListProxySwitchLogs(ctx, 30); rerr == nil {
			for _, l := range rows {
				v.Switches = append(v.Switches, proxySwitchJSON{
					Group: l.GroupName, FromNode: l.FromNode, ToNode: l.ToNode,
					Reason: l.Reason, CreatedAt: l.CreatedAt,
				})
			}
		}
	}
	return v
}

// GET /proxy
func (s *Server) handleProxyPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "proxy", "proxy", "出网", s.proxyViewFor(r))
}

// redirectProxy 重定向回 /proxy 并带提示。
func redirectProxy(w http.ResponseWriter, r *http.Request, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	loc := "/proxy"
	if enc := q.Encode(); enc != "" {
		loc += "?" + enc
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// POST /proxy/probe
func (s *Server) handleProxyProbePage(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		redirectProxy(w, r, "", "出网管理未启用")
		return
	}
	res := s.proxyMgr.Probe(r.Context())
	s.recordProxyOutcome(r.Context(), res, false, nil)
	if res.OK {
		redirectProxy(w, r, fmt.Sprintf("目标站可达（HTTP %d，%dms）", res.Status, res.LatencyMS), "")
		return
	}
	redirectProxy(w, r, "", "目标站不可达: "+res.Detail)
}

// POST /proxy/recover
func (s *Server) handleProxyRecoverPage(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		redirectProxy(w, r, "", "出网管理未启用")
		return
	}
	res, switched, err := s.proxyMgr.Recover(r.Context())
	s.recordProxyOutcome(r.Context(), res, switched, err)
	if err != nil {
		redirectProxy(w, r, "", "自愈失败: "+err.Error())
		return
	}
	msg := fmt.Sprintf("目标站可达（HTTP %d，%dms）", res.Status, res.LatencyMS)
	if switched {
		msg = "已换节点并恢复：" + msg
	}
	redirectProxy(w, r, msg, "")
}

// POST /proxy/switch
func (s *Server) handleProxySwitchPage(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		redirectProxy(w, r, "", "出网管理未启用")
		return
	}
	_ = r.ParseForm()
	group := strings.TrimSpace(r.FormValue("group"))
	node := strings.TrimSpace(r.FormValue("node"))
	if node == "" {
		redirectProxy(w, r, "", "缺少节点名")
		return
	}
	before, _ := s.proxyMgr.CurrentNode(r.Context())
	if err := s.proxyMgr.Switch(r.Context(), group, node); err != nil {
		redirectProxy(w, r, "", "切换失败: "+err.Error())
		return
	}
	if s.st != nil {
		_ = s.st.InsertProxySwitchLog(r.Context(), store.ProxySwitchLog{
			GroupName: group, FromNode: before, ToNode: node, Reason: "手动切换",
		})
	}
	res := s.proxyMgr.Probe(r.Context())
	s.recordProxyOutcome(r.Context(), res, false, nil)
	redirectProxy(w, r, fmt.Sprintf("已切换到 %s（目标站 %s，%dms）", node, map[bool]string{true: "可达", false: "不可达"}[res.OK], res.LatencyMS), "")
}

// POST /proxy/refresh
func (s *Server) handleProxyRefreshPage(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		redirectProxy(w, r, "", "出网管理未启用")
		return
	}
	providers, err := s.proxyMgr.Providers(r.Context())
	if err != nil {
		redirectProxy(w, r, "", "读取 provider 失败: "+err.Error())
		return
	}
	name := ""
	for _, p := range providers {
		if p.VehicleType == "HTTP" {
			name = p.Name
			break
		}
	}
	if name == "" {
		redirectProxy(w, r, "", "没有可刷新的订阅 provider")
		return
	}
	if err := s.proxyMgr.RefreshProvider(r.Context(), name); err != nil {
		redirectProxy(w, r, "", "刷新失败: "+err.Error())
		return
	}
	redirectProxy(w, r, "已触发订阅更新: "+name, "")
}
