package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// Prober 通过代理出口**真实请求目标站**，判定这条出口能不能干活。
// 这是业务口径：延迟好不等于目标站可达（限流、封锁、节点只通部分站点都很常见）。
type Prober struct {
	Client  *http.Client // 带代理的客户端
	Target  string       // 目标地址（如 TMDB /configuration）
	Key     string       // 凭据（v4 Token 走 Authorization 头，v3 Key 走 api_key 参数）
	Timeout time.Duration
}

// ProbeResult 是一次探活结果。
type ProbeResult struct {
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Detail    string `json:"detail,omitempty"`
	At        string `json:"at"`
}

// Probe 发一次请求做可达性判定：拿到任何 HTTP 响应即视为可达（401 说明网络通、只是凭据问题）。
func (p *Prober) Probe(ctx context.Context) ProbeResult {
	res := ProbeResult{At: time.Now().UTC().Format(time.RFC3339)}
	if p == nil || p.Client == nil || strings.TrimSpace(p.Target) == "" {
		res.Detail = "未配置探活地址或客户端"
		return res
	}
	target := p.Target
	if key := strings.TrimSpace(p.Key); key != "" && !strings.HasPrefix(key, "eyJ") {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "api_key=" + key
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	if key := strings.TrimSpace(p.Key); key != "" && strings.HasPrefix(key, "eyJ") {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	start := time.Now()
	resp, err := p.Client.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// 代理连不上上游时 mihomo 会回 502/503/504 网关错误——那是「不通」，不能当可达。
		res.OK = false
		res.Detail = fmt.Sprintf("HTTP %d（网关错误：出口到目标站不通）", resp.StatusCode)
	default:
		// 目标站自己回的响应（含 401/403 鉴权错）说明链路是通的。
		res.OK = true
		res.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return res
}

// Manager 负责出网自愈：探目标站 → 不通就换节点再探。
type Manager struct {
	ctl      *Client
	prober   *Prober
	group    string // 可手动切节点的组（URLTest/Fallback 也可切）
	attempts int    // 自愈最多换几个节点
	logf     func(format string, args ...any)
}

// ManagerOption 是 Manager 的可选参数。
type ManagerOption func(*Manager)

// WithGroup 指定要管理的节点组。
func WithGroup(group string) ManagerOption {
	return func(m *Manager) { m.group = strings.TrimSpace(group) }
}

// WithAttempts 指定自愈最多换几个节点。
func WithAttempts(n int) ManagerOption {
	return func(m *Manager) { m.attempts = n }
}

// WithLogger 指定日志函数。
func WithLogger(f func(format string, args ...any)) ManagerOption {
	return func(m *Manager) { m.logf = f }
}

// NewManager 构造出网自愈管理器。
func NewManager(ctl *Client, prober *Prober, opts ...ManagerOption) *Manager {
	m := &Manager{ctl: ctl, prober: prober, group: "自动选择", attempts: 3}
	m.logf = func(format string, args ...any) { log.Printf(format, args...) }
	for _, o := range opts {
		o(m)
	}
	if m.attempts <= 0 {
		m.attempts = 3
	}
	return m
}

// Group 返回当前管理的组名。
func (m *Manager) Group() string { return m.group }

// Probe 探当前出口（不切换节点）。
func (m *Manager) Probe(ctx context.Context) ProbeResult {
	if m.prober == nil {
		return ProbeResult{OK: false, Detail: "未配置探活器"}
	}
	return m.prober.Probe(ctx)
}

// Recover 出网自愈：先探当前出口；不通则依次换候选节点再探。
// 返回最终的探活结果与是否发生了切换。
// 候选节点来自管理组的成员；切不动（不是真节点，如订阅自带的说明项）会被跳过。
func (m *Manager) Recover(ctx context.Context) (ProbeResult, bool, error) {
	res := m.Probe(ctx)
	if res.OK {
		return res, false, nil
	}
	before, _ := m.currentNode(ctx)
	m.logf("proxy: 出口探测失败（%s），开始换节点自愈（组=%s）", res.Detail, m.group)
	candidates, err := m.candidates(ctx, before)
	if err != nil {
		return res, false, err
	}
	tried := 0
	for _, node := range candidates {
		if tried >= m.attempts {
			break
		}
		tried++
		if err := m.ctl.Switch(ctx, m.group, node); err != nil {
			continue // 不是真节点 / 切不动 → 跳过
		}
		r2 := m.Probe(ctx)
		if r2.OK {
			m.logf("proxy: 换节点自愈成功（%s → %s，%dms）", before, node, r2.LatencyMS)
			return r2, true, nil
		}
		m.logf("proxy: 节点 %s 仍不可达（%s）", node, r2.Detail)
	}
	return res, tried > 0, errors.New("proxy: 候选节点均不可达")
}

// Providers 返回订阅 provider 列表。
func (m *Manager) Providers(ctx context.Context) ([]Provider, error) {
	return m.ctl.Providers(ctx)
}

// RefreshProvider 触发订阅更新。
func (m *Manager) RefreshProvider(ctx context.Context, name string) error {
	return m.ctl.RefreshProvider(ctx, name)
}

// CurrentNode 返回管理组当前选中的节点。
func (m *Manager) CurrentNode(ctx context.Context) (string, error) {
	return m.currentNode(ctx)
}

// Switch 手动切换组内节点（组名为空时用管理组）。
func (m *Manager) Switch(ctx context.Context, group, node string) error {
	if strings.TrimSpace(group) == "" {
		group = m.group
	}
	return m.ctl.Switch(ctx, group, node)
}

// currentNode 返回管理组当前选中的节点。
func (m *Manager) currentNode(ctx context.Context) (string, error) {
	g, err := m.ctl.Group(ctx, m.group)
	if err != nil {
		return "", err
	}
	return g.Info.Now, nil
}

// candidates 返回候选节点（排除当前节点与内置项）。
func (m *Manager) candidates(ctx context.Context, exclude string) ([]string, error) {
	g, err := m.ctl.Group(ctx, m.group)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range g.Info.All {
		if name == exclude || name == "" {
			continue
		}
		if isBuiltin(name) {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}

// isBuiltin 判断是否 mihomo 内置项（不能作为节点切换的目标）。
func isBuiltin(name string) bool {
	switch name {
	case "DIRECT", "REJECT", "REJECT-DROP", "PASS", "PASS-RULE", "COMPATIBLE", "GLOBAL":
		return true
	}
	return false
}

// Status 是出网状态视图（页面与 API 共用）。
type Status struct {
	Version   string      `json:"version,omitempty"`
	Groups    []Group     `json:"groups"`
	Providers []Provider  `json:"providers"`
	Managed   string      `json:"managed_group"`
	Current   string      `json:"current_node"`
	Probe     ProbeResult `json:"probe"`
	Mode      string      `json:"mode,omitempty"`
	MixedPort int         `json:"mixed_port,omitempty"`
	AllowLAN  bool        `json:"allow_lan"`
	CheckedAt string      `json:"checked_at"`
}

// Status 取当前出网状态（组、订阅 provider、当前节点）。
func (m *Manager) Status(ctx context.Context) (Status, error) {
	st := Status{Managed: m.group, CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	if v, err := m.ctl.Version(ctx); err == nil {
		st.Version = v
	}
	if groups, err := m.ctl.Groups(ctx); err == nil {
		st.Groups = groups
	}
	if providers, err := m.ctl.Providers(ctx); err == nil {
		st.Providers = providers
	}
	if node, err := m.currentNode(ctx); err == nil {
		st.Current = node
	}
	if cfg, err := m.ctl.Config(ctx); err == nil {
		if mode, ok := cfg["mode"].(string); ok {
			st.Mode = mode
		}
		if port, ok := cfg["mixed-port"].(float64); ok {
			st.MixedPort = int(port)
		}
		if lan, ok := cfg["allow-lan"].(bool); ok {
			st.AllowLAN = lan
		}
	}
	st.Probe = m.Probe(ctx)
	return st, nil
}

// Summary 返回出网代理订阅的**脱敏摘要**（BR-11.4）：节点数 / 策略组数 / 规则数。
// 不含订阅内容、节点地址或任何凭据——只做计数，供配置快照使用。
func (m *Manager) Summary(ctx context.Context) (groups, nodes, rules int, err error) {
	if m == nil || m.ctl == nil {
		return 0, 0, 0, errors.New("proxy: 出网管理未启用")
	}
	return Summarize(ctx, m.ctl)
}

// Summarize 用控制口客户端统计脱敏摘要（节点数 / 策略组数 / 规则数），供 CLI/校验复用。
func Summarize(ctx context.Context, c *Client) (groups, nodes, rules int, err error) {
	if c == nil {
		return 0, 0, 0, errors.New("proxy: 控制口客户端为空")
	}
	all, perr := c.Proxies(ctx)
	if perr != nil {
		return 0, 0, 0, perr
	}
	for _, info := range all {
		if IsGroupType(info.Type) {
			groups++
			continue
		}
		if isBuiltinProxy(info.Type) {
			continue
		}
		nodes++
	}
	rc, rerr := c.RulesCount(ctx)
	if rerr != nil {
		return groups, nodes, 0, rerr
	}
	return groups, nodes, rc, nil
}

func isBuiltinProxy(t string) bool {
	switch t {
	case "Direct", "Reject", "RejectDrop", "Pass", "Compatible", "PassRule":
		return true
	}
	return false
}
