// guard.go BR-8 不变量守护：Inspector 接线、周期校验与 REST API。
//
// 四条不变量（详见 docs/tech/br-08-invariant-guard.md）：
//
//	INV-1 Emby 侧不得刮削（库选项/服务器配置/用户策略里的刮削与写入开关）
//	INV-2 禁止资源转码（用户策略里的转码/转封装开关）
//	INV-3 元数据经代理出网（经代理探 TMDB 是否可达）
//	INV-4 客户端经中枢入口（入口与 Emby 原始实例的 ServerId 一致）
package server

import (
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"pandanexus/internal/guard"
	"pandanexus/internal/health"
	"pandanexus/internal/httpclient"
)

// prepareGuard 构造 BR-8 守护服务。
func (s *Server) prepareGuard() {
	if s.guard != nil || s.st == nil {
		return
	}
	embyBase := strings.TrimSpace(s.cfg.Emby.BaseURL)
	if embyBase == "" {
		embyBase = "http://127.0.0.1:8096"
	}
	insp := guard.NewEmbyInspector(embyBase, s.cfg.Emby.APIKey, 10*time.Second)

	// INV-3：经代理探 TMDB。代理地址非法时不静默直连——该条按破坏处理。
	if pc, err := httpclient.New(s.cfg.Proxy.URL, 15*time.Second); err != nil {
		log.Printf("guard: 代理配置非法（proxy.url），INV-3 判定为不可达: %v", err)
	} else {
		insp.ProxyClient = pc
	}
	insp.ProxyProbeKey = s.cfg.TMDB.APIKey
	if base := strings.TrimRight(strings.TrimSpace(s.cfg.TMDB.BaseURL), "/"); base != "" {
		insp.ProxyProbeURL = base + "/configuration"
	}

	// 告警：写 alert_state / notify_log；通知通道由 prepareNotifiers 统一构造（见 notify.go）。
	alerter := s.alerts
	if alerter == nil {
		alerter = health.NewManager(s.st, nil)
	}
	s.guard = guard.NewService(s.st, insp, alerter, s.guardEntryBase(), embyBase)
}

// guardEntryBase 返回入口层（网关）的 /emby 前缀地址（INV-4 比对 ServerId 用）。
func (s *Server) guardEntryBase() string {
	addr := strings.TrimSpace(s.cfg.Gateway.Addr)
	if addr == "" {
		return "http://127.0.0.1:8080/emby"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://127.0.0.1:8080/emby"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/emby"
}

// Guard 返回不变量守护服务。
func (s *Server) Guard() *guard.Service { return s.guard }

// registerGuardRoutes 注册 BR-8 的 REST API（全部需会话）。
func (s *Server) registerGuardRoutes() {
	s.mux.HandleFunc("GET /api/v1/invariants", s.withAuth(s.handleAPIInvariants))
	s.mux.HandleFunc("POST /api/v1/invariants/check", s.withAuth(s.handleAPIInvariantsCheck))
}

type invariantCheckJSON struct {
	API       string `json:"api"`
	FieldPath string `json:"field_path"`
	Value     string `json:"value"`
	Verdict   string `json:"verdict"`
	ReadAt    string `json:"read_at"`
	Detail    string `json:"detail,omitempty"`
}

type invariantJSON struct {
	Invariant string               `json:"invariant"`
	Verdict   string               `json:"verdict"`
	FirstSeen string               `json:"first_seen_at,omitempty"`
	Checks    []invariantCheckJSON `json:"checks"`
}

// handleAPIInvariants 返回四条不变量的当前判定与取值来源（BR-8.5 留证）。
func (s *Server) handleAPIInvariants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	items := make([]invariantJSON, 0, 4)
	for _, inv := range []string{guard.INV1, guard.INV2, guard.INV3, guard.INV4} {
		it := invariantJSON{Invariant: inv, Verdict: guard.VerdictNoSignal}
		if state, firstSeen, err := s.st.GetInvariantState(ctx, inv); err == nil && state != "" {
			it.Verdict = state
			it.FirstSeen = firstSeen
		}
		if cs, err := s.st.LatestInvariantChecks(ctx, inv); err == nil {
			for _, c := range cs {
				it.Checks = append(it.Checks, invariantCheckJSON{
					API: c.API, FieldPath: c.FieldPath, Value: c.Value,
					Verdict: c.Verdict, ReadAt: c.ReadAt, Detail: c.Detail,
				})
			}
		}
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleAPIInvariantsCheck 立即执行一轮校验（不等周期）。
func (s *Server) handleAPIInvariantsCheck(w http.ResponseWriter, r *http.Request) {
	if s.guard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "不变量守护未启用"})
		return
	}
	rep, err := s.guard.Check(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
