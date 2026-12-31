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
