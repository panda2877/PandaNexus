// proxy.go BR-7 出网管理：mihomo 控制口接线、目标站可达性探活、换节点自愈与 REST API。
//
// 口径（2026-12-30 在 xibei16g 的 mihomo v1.19.36 实测定）：provider 里的订阅节点不在
// 顶层 /proxies，节点级 delay 接口 404，**所以「按节点测延迟」不可行**；可用的是
// PUT /proxies/{group} 把组切到指定节点（URLTest/Fallback 组也能切），再经该出口
// 真实请求目标站判定能否干活。
package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"pandanexus/internal/httpclient"
	"pandanexus/internal/proxy"
	"pandanexus/internal/store"
)

// mihomoSecretName 是 mihomo 控制口 secret 在凭据库里的凭据名。
const mihomoSecretName = "mihomo_secret"

// prepareProxy 构造出网管理器（mihomo 控制口 + 经代理的目标站探活）。
func (s *Server) prepareProxy() {
	if s.proxyMgr != nil {
		return
	}
	ctrl := strings.TrimSpace(s.cfg.Proxy.Controller)
	if ctrl == "" {
		return
	}
	secret := strings.TrimSpace(s.cfg.Proxy.ControllerSecret)
	if secret == "" && s.cred != nil {
		if k, err := s.cred.GetSecret(context.Background(), mihomoSecretName); err == nil {
			secret = strings.TrimSpace(k)
		}
	}
	timeout := time.Duration(s.cfg.Proxy.ProbeTimeoutSec) * time.Second
	pc, err := httpclient.New(s.cfg.Proxy.URL, timeout)
	if err != nil {
		log.Printf("proxy: 出网代理配置非法（proxy.url），节点自愈不可用: %v", err)
		return
	}
	ctl := proxy.NewClient(ctrl, secret, 10*time.Second)
	prober := &proxy.Prober{
		Client:  pc,
		Target:  s.cfg.Proxy.ProbeURL,
		Key:     s.cfg.TMDB.APIKey,
		Timeout: timeout,
	}
	s.proxyMgr = proxy.NewManager(ctl, prober,
		proxy.WithGroup(s.cfg.Proxy.Group),
		proxy.WithAttempts(s.cfg.Proxy.RecoverAttempts),
	)
	log.Printf("proxy: 出网管理已启用（控制口=%s 组=%s 探活=%s）", ctrl, s.cfg.Proxy.Group, s.cfg.Proxy.ProbeURL)
}

// Proxy 返回出网管理器（未配置控制口时为 nil）。
func (s *Server) Proxy() *proxy.Manager { return s.proxyMgr }

// proxyRecoverHook 给 BR-4 刮削用的出网自愈钩子：探不通就换节点，成功后刮削可重试。
func (s *Server) proxyRecoverHook(ctx context.Context) bool {
	if s.proxyMgr == nil {
		return false
	}
	res, switched, err := s.proxyMgr.Recover(ctx)
	s.recordProxyOutcome(ctx, res, switched, err)
	return err == nil && res.OK
}

// recordProxyOutcome 把探活结果与切换记录落库（页面与告警可回看）。
func (s *Server) recordProxyOutcome(ctx context.Context, res proxy.ProbeResult, switched bool, err error) {
	if s.st == nil {
		return
	}
	group := s.cfg.Proxy.Group
	node := ""
	if s.proxyMgr != nil {
		if n, nerr := s.proxyMgr.CurrentNode(ctx); nerr == nil {
			node = n
		}
	}
	detail := res.Detail
	if err != nil {
		detail = err.Error()
	}
	if node != "" {
		_ = s.st.UpsertProxyNodeState(ctx, store.ProxyNodeState{
			Name: node, GroupName: group, Alive: res.OK,
			LatencyMS: res.LatencyMS, LastCheck: res.At, Detail: detail,
		})
	}
	if switched {
		_ = s.st.InsertProxySwitchLog(ctx, store.ProxySwitchLog{
			GroupName: group, FromNode: node, ToNode: node,
			Reason: "出网自愈换节点：" + detail,
		})
	}
}

// registerProxyRoutes 注册出网管理的 REST API（全部需会话）。
func (s *Server) registerProxyRoutes() {
	s.mux.HandleFunc("GET /api/v1/proxy/status", s.withAuth(s.handleAPIProxyStatus))
	s.mux.HandleFunc("POST /api/v1/proxy/probe", s.withAuth(s.handleAPIProxyProbe))
	s.mux.HandleFunc("POST /api/v1/proxy/recover", s.withAuth(s.handleAPIProxyRecover))
	s.mux.HandleFunc("POST /api/v1/proxy/switch", s.withAuth(s.handleAPIProxySwitch))
	s.mux.HandleFunc("POST /api/v1/proxy/refresh", s.withAuth(s.handleAPIProxyRefresh))
}

type proxyNodeJSON struct {
	Name      string `json:"name"`
	Group     string `json:"group"`
	Alive     bool   `json:"alive"`
	LatencyMS int64  `json:"latency_ms"`
	LastCheck string `json:"last_check"`
	Detail    string `json:"detail,omitempty"`
}

type proxySwitchJSON struct {
	Group     string `json:"group"`
	FromNode  string `json:"from_node"`
	ToNode    string `json:"to_node"`
	Reason    string `json:"reason"`
	CreatedAt string `json:"created_at"`
}

// handleAPIProxyStatus 出网状态：组、订阅 provider、当前节点、探活结果、节点健康与切换记录。
func (s *Server) handleAPIProxyStatus(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "出网管理未启用（proxy.controller 未配置）"})
		return
	}
	ctx := r.Context()
	st, err := s.proxyMgr.Status(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	nodes := []proxyNodeJSON{}
	if s.st != nil {
		if rows, rerr := s.st.ListProxyNodeStates(ctx, 50); rerr == nil {
			for _, n := range rows {
				nodes = append(nodes, proxyNodeJSON{
					Name: n.Name, Group: n.GroupName, Alive: n.Alive,
					LatencyMS: n.LatencyMS, LastCheck: n.LastCheck, Detail: n.Detail,
				})
			}
		}
	}
	switches := []proxySwitchJSON{}
	if s.st != nil {
		if rows, rerr := s.st.ListProxySwitchLogs(ctx, 30); rerr == nil {
			for _, l := range rows {
				switches = append(switches, proxySwitchJSON{
					Group: l.GroupName, FromNode: l.FromNode, ToNode: l.ToNode,
					Reason: l.Reason, CreatedAt: l.CreatedAt,
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": st.Version, "mode": st.Mode, "mixed_port": st.MixedPort, "allow_lan": st.AllowLAN,
		"managed_group": st.Managed, "current_node": st.Current, "probe": st.Probe,
		"groups": st.Groups, "providers": st.Providers,
		"nodes": nodes, "switches": switches,
	})
}

// handleAPIProxyProbe 立即做一次目标站可达性探活（不换节点）。
func (s *Server) handleAPIProxyProbe(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "出网管理未启用"})
		return
	}
	res := s.proxyMgr.Probe(r.Context())
	s.recordProxyOutcome(r.Context(), res, false, nil)
	writeJSON(w, http.StatusOK, res)
}

// handleAPIProxyRecover 触发出网自愈：探不通就换节点重试。
func (s *Server) handleAPIProxyRecover(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "出网管理未启用"})
		return
	}
	res, switched, err := s.proxyMgr.Recover(r.Context())
	s.recordProxyOutcome(r.Context(), res, switched, err)
	if err != nil && !res.OK {
		writeJSON(w, http.StatusBadGateway, map[string]any{"probe": res, "switched": switched, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"probe": res, "switched": switched})
}

type proxySwitchRequest struct {
	Group string `json:"group"`
	Node  string `json:"node"`
}

// handleAPIProxySwitch 手动切换节点。
func (s *Server) handleAPIProxySwitch(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "出网管理未启用"})
		return
	}
	var req proxySwitchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
		return
	}
	group := strings.TrimSpace(req.Group)
	if group == "" {
		group = s.cfg.Proxy.Group
	}
	node := strings.TrimSpace(req.Node)
	if node == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 node"})
		return
	}
	before := ""
	if n, nerr := s.proxyMgr.CurrentNode(r.Context()); nerr == nil {
		before = n
	}
	if err := s.proxyMgr.Switch(r.Context(), group, node); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if s.st != nil {
		_ = s.st.InsertProxySwitchLog(r.Context(), store.ProxySwitchLog{
			GroupName: group, FromNode: before, ToNode: node, Reason: "手动切换",
		})
	}
	res := s.proxyMgr.Probe(r.Context())
	s.recordProxyOutcome(r.Context(), res, false, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group, "node": node, "probe": res})
}

type proxyRefreshRequest struct {
	Provider string `json:"provider"`
}

// handleAPIProxyRefresh 触发订阅更新（mihomo 重新拉取 provider）。
func (s *Server) handleAPIProxyRefresh(w http.ResponseWriter, r *http.Request) {
	if s.proxyMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "出网管理未启用"})
		return
	}
	var req proxyRefreshRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	name := strings.TrimSpace(req.Provider)
	if name == "" {
		providers, err := s.proxyMgr.Providers(r.Context())
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		for _, p := range providers {
			if p.VehicleType == "HTTP" {
				name = p.Name
				break
			}
		}
	}
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可刷新的订阅 provider"})
		return
	}
	if err := s.proxyMgr.RefreshProvider(r.Context(), name); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider": name})
}
