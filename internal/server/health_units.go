// health_units.go BR-7 周期巡检接线、应用单元视图与交叉验证。
//
// 负责：
//   - 构造真实探测项（存活 / 功能 / 深探测），注册到共享 health.Manager 与 ProbeLoop；
//   - 把探测结果按「应用单元」聚合（存活、功能、深探测、端口、最近探测时间、最近异常原因、
//     首次失败与持续时长 BR-7.11、无信号源 BR-7.12）；
//   - 外部探测与内部任务状态交叉验证（BR-7.4）；
//   - /health 页面「应用单元」卡片与 GET /api/v1/health/units。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/httpclient"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/organize"
	"pandanexus/internal/store"
)

// 告警去重键（固定，供去重与恢复关闭）。
const (
	alertKeyCrossValidateTMDB = "cross_validate:tmdb_metadata"
)

// healthUnitSpec 描述一个应用单元由哪些探测目标支撑。
type healthUnitSpec struct {
	Name     string
	Label    string
	Port     string
	Endpoint string
	Alive    string // 存活探测目标名
	Function string // 功能可用探测目标名
	Deep     string // 深探测目标名
}

// HealthUnitJSON 是应用单元视图（/api/v1/health/units 与 /health 页面共用）。
type HealthUnitJSON struct {
	Name            string `json:"name"`
	Label           string `json:"label"`
	Alive           string `json:"alive"`
	Function        string `json:"function,omitempty"`
	Deep            string `json:"deep,omitempty"`
	Port            string `json:"port,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	LastProbeAt     string `json:"last_probe_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	FirstFailureAt  string `json:"first_failure_at,omitempty"`
	FailureDuration string `json:"failure_duration,omitempty"`
	FirstFailure    string `json:"first_failure,omitempty"`
	NoSignal        bool   `json:"no_signal"`
}

// healthProbeSnapshot 是最近一次探测结果（交叉验证用）。
type healthProbeSnapshot struct {
	res health.ProbeResult
	at  time.Time
}

// quarkProbeFn 可被测试覆盖（夸克接口探测）。
var quarkProbeFn = func(ctx context.Context, hc *http.Client, cookie string) (bool, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://drive-pc.quark.cn/1/clouddrive/member?pr=ucpro&fr=pc", nil)
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		Status  int    `json:"status"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &env)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && (env.Code == 0 || env.Status == 200) {
		return true, "夸克接口可用", nil
	}
	msg := env.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 120 {
			msg = msg[:120]
		}
	}
	return false, fmt.Sprintf("HTTP %d code=%d %s", resp.StatusCode, env.Code, msg), nil
}

// prepareHealth 构造并注册 BR-7 探测项与周期巡检器。
func (s *Server) prepareHealth() {
	if s.alerts == nil {
		s.alerts = health.NewManager(s.st, s.notifiers)
	}
	s.healthResults = map[string]healthProbeSnapshot{}
	timeout := time.Duration(s.cfg.Health.ProbeTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 8 * time.Second
	}

	_, centralPort := endpointPort(s.cfg.Server.Addr, "http")
	embyAddr, embyPort := endpointPort(s.cfg.Emby.BaseURL, "http")
	proxyAddr, proxyPort := endpointPort(s.cfg.Proxy.URL, "socks5")
	mihomoAddr, mihomoPort := endpointPort(s.cfg.Proxy.Controller, "http")

	// 出网 client（按 proxy.routes 分流；与刮削/搜盘同一套出网口径）。
	tmdbClient, tmdbClientErr := httpclient.Routing(s.cfg.Proxy.URL, s.cfg.Proxy.Routes, timeout)

	specs := []health.ProbeSpec{
		// ---------- 存活（默认 60s） ----------
		{Name: "central", Kind: health.KindAlive, Prober: s.centralAliveProbe()},
		{Name: "emby", Kind: health.KindAlive, Prober: tcpProbe(embyAddr, timeout)},
		{Name: "proxy", Kind: health.KindAlive, Prober: tcpProbe(proxyAddr, timeout)},
		{Name: "mihomo", Kind: health.KindAlive, Prober: tcpProbe(mihomoAddr, timeout)},
		// ---------- 功能可用（默认 5min） ----------
		{Name: "tmdb", Kind: health.KindFunction, Prober: s.tmdbProbe(tmdbClient, tmdbClientErr, timeout)},
		{Name: "p115", Kind: health.KindFunction, Prober: s.p115Probe(timeout)},
		{Name: "quark", Kind: health.KindFunction, Prober: s.quarkProbe(timeout)},
		{Name: "emby_api", Kind: health.KindFunction, Prober: s.embyAPIProbe(timeout)},
		// ---------- 深探测（默认 10min） ----------
		{Name: "invalid_ratio", Kind: health.KindDeep, Prober: s.invalidRatioProbe()},
		{Name: "transfer_failed", Kind: health.KindDeep, Prober: s.transferFailedProbe()},
		{Name: "organize_backlog", Kind: health.KindDeep, Prober: s.organizeBacklogProbe()},
		{Name: "cross_validate_tmdb", Kind: health.KindDeep, AlertKey: alertKeyCrossValidateTMDB, Prober: s.crossValidateTMDBProbe()},
		{Name: "cross_validate_netdisk_115", Kind: health.KindDeep, AlertKey: alertKeyCrossValidateNetdisk115, Prober: s.crossValidateNetdisk115Probe()},
		{Name: "cross_validate_quark", Kind: health.KindDeep, AlertKey: alertKeyCrossValidateQuark, Prober: s.crossValidateQuarkProbe()},
		// BR-10.5：暴露面清单端口/HTTP 自动探活，结果并入 BR-7 probe_record/告警。
		{Name: "exposure", Kind: health.KindDeep, AlertKey: "probe:exposure", Prober: s.exposureProbe(timeout)},
	}

	s.healthUnitSpecs = []healthUnitSpec{
		{Name: "central", Label: "中枢自身", Alive: "central", Port: centralPort, Endpoint: s.cfg.Server.Addr},
		{Name: "emby", Label: "Emby", Alive: "emby", Function: "emby_api", Port: embyPort, Endpoint: s.cfg.Emby.BaseURL},
		{Name: "proxy", Label: "出网代理", Alive: "proxy", Function: "tmdb", Port: proxyPort, Endpoint: s.cfg.Proxy.URL},
		{Name: "mihomo", Label: "mihomo 控制口", Alive: "mihomo", Port: mihomoPort, Endpoint: s.cfg.Proxy.Controller},
		{Name: "p115", Label: "115 网盘", Function: "p115"},
		{Name: "quark", Label: "夸克网盘", Function: "quark"},
		{Name: "invalid_ratio", Label: "直链失效比例", Deep: "invalid_ratio"},
		{Name: "transfer_failed", Label: "失败转存任务", Deep: "transfer_failed"},
		{Name: "organize_backlog", Label: "待整理滞留", Deep: "organize_backlog"},
		{Name: "cross_validate_tmdb", Label: "交叉验证（TMDB/刮削）", Deep: "cross_validate_tmdb"},
		{Name: "cross_validate_netdisk_115", Label: "交叉验证（115/整理）", Deep: "cross_validate_netdisk_115"},
		{Name: "cross_validate_quark", Label: "交叉验证（夸克/中转）", Deep: "cross_validate_quark"},
		{Name: "exposure", Label: "暴露面可达性（BR-10.5）", Deep: "exposure", Endpoint: s.entryListenAddr()},
	}

	loopCfg := health.LoopConfig{
		AliveInterval:      time.Duration(s.cfg.Health.AliveIntervalSec) * time.Second,
		FunctionInterval:   time.Duration(s.cfg.Health.FunctionIntervalSec) * time.Second,
		DeepInterval:       time.Duration(s.cfg.Health.DeepIntervalSec) * time.Second,
		BackoffBase:        time.Duration(s.cfg.Health.BackoffBaseSec) * time.Second,
		BackoffMax:         time.Duration(s.cfg.Health.BackoffMaxSec) * time.Second,
		FailAlertThreshold: s.cfg.Health.FailAlertThreshold,
		OnResult: func(res health.ProbeResult) {
			s.healthMu.Lock()
			if s.healthResults == nil {
				s.healthResults = map[string]healthProbeSnapshot{}
			}
			s.healthResults[res.Target] = healthProbeSnapshot{res: res, at: time.Now().UTC()}
			s.healthMu.Unlock()
		},
	}
	// BR-11.1：周期巡检每轮产出报告轮次，经 RoundReporter 接口注入 report.Service
	// （health 不反向依赖 server；report 目录由 prepareWeb 按 cfg.Data.Dir 初始化）。
	if s.report != nil {
		loopCfg.Reporter = s.report
	}
	s.healthLoop = health.NewProbeLoop(s.alerts, specs, loopCfg)
}

// HealthLoop 返回周期巡检器（serve 启动时按 cfg.Health.Enabled 决定是否 go Loop）。
func (s *Server) HealthLoop() *health.ProbeLoop { return s.healthLoop }

// ---------- 探测项实现 ----------

func tcpProbe(addr string, timeout time.Duration) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		if strings.TrimSpace(addr) == "" {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "未配置地址"}
		}
		d := net.Dialer{Timeout: timeout}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		conn, err := d.DialContext(cctx, "tcp", addr)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: fmt.Sprintf("TCP %s 连接失败：%v", addr, err)}
		}
		_ = conn.Close()
		return health.ProbeResult{Result: health.ResultOK, Detail: "TCP " + addr + " 可连接"}
	}
}

func (s *Server) centralAliveProbe() health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		if s.st == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "数据库未初始化"}
		}
		if _, err := s.st.CountLibraryIndexTasks(ctx); err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "数据库 ping 失败：" + err.Error()}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: "数据库 ping 正常"}
	}
}

func (s *Server) tmdbProbe(hc *http.Client, clientErr error, timeout time.Duration) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		apiKey := strings.TrimSpace(s.cfg.TMDB.APIKey)
		if apiKey == "" {
			apiKey = strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
		}
		if apiKey == "" {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "未配置 tmdb.api_key"}
		}
		if clientErr != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "出网客户端构造失败：" + clientErr.Error()}
		}
		base := strings.TrimRight(strings.TrimSpace(s.cfg.TMDB.BaseURL), "/")
		if base == "" {
			base = "https://api.themoviedb.org/3"
		}
		target := base + "/configuration"
		if !strings.HasPrefix(apiKey, "eyJ") {
			target += "?api_key=" + url.QueryEscape(apiKey)
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, target, nil)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "构造请求失败：" + err.Error()}
		}
		if strings.HasPrefix(apiKey, "eyJ") {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		start := time.Now()
		resp, err := hc.Do(req)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: fmt.Sprintf("TMDB 请求失败（%dms）：%v", time.Since(start).Milliseconds(), err)}
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return health.ProbeResult{Result: health.ResultOK, Detail: fmt.Sprintf("TMDB HTTP %d（%dms）", resp.StatusCode, time.Since(start).Milliseconds())}
		}
		return health.ProbeResult{Result: health.ResultFailed, Detail: fmt.Sprintf("TMDB HTTP %d", resp.StatusCode)}
	}
}

func (s *Server) p115Cookie(ctx context.Context) string {
	if s.cred != nil {
		if c, err := s.cred.GetCookie(ctx, "p115"); err == nil && strings.TrimSpace(c) != "" {
			return strings.TrimSpace(c)
		}
	}
	return strings.TrimSpace(s.cfg.Netdisk.P115Cookie)
}

// p115CheckCookieFn 可被测试 / 离线 verify 覆盖（115 验活；默认走 *netdisk.P115.CheckCookie）。
var p115CheckCookieFn = func(ctx context.Context, p *netdisk.P115, cookie string) (bool, string, error) {
	return p.CheckCookie(ctx, cookie)
}

// SetP115CheckCookieFn 覆盖 115 验活函数，返回恢复原实现的函数（离线 verify / 测试注入用，不真连 115）。
func SetP115CheckCookieFn(fn func(ctx context.Context, p *netdisk.P115, cookie string) (bool, string, error)) func() {
	orig := p115CheckCookieFn
	if fn != nil {
		p115CheckCookieFn = fn
	}
	return func() { p115CheckCookieFn = orig }
}

func (s *Server) p115Probe(timeout time.Duration) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		cookie := s.p115Cookie(ctx)
		if cookie == "" {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "未绑定 115 凭据"}
		}
		if s.p115 == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "115 客户端未初始化"}
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		ok, msg, err := p115CheckCookieFn(cctx, s.p115, cookie)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "115 验活失败：" + err.Error()}
		}
		if !ok {
			detail := "115 Cookie 无效"
			if strings.TrimSpace(msg) != "" {
				detail += "：" + msg
			}
			return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: "115 Cookie 有效"}
	}
}

func (s *Server) quarkCookie(ctx context.Context) string {
	if s.cred != nil {
		if c, err := s.cred.GetCookie(ctx, "quark"); err == nil && strings.TrimSpace(c) != "" {
			return strings.TrimSpace(c)
		}
	}
	return strings.TrimSpace(s.cfg.Netdisk.QuarkCookie)
}

func (s *Server) quarkProbe(timeout time.Duration) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		cookie := s.quarkCookie(ctx)
		if cookie == "" {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"}
		}
		// BR-R1：夸克处于风控冷却中时不发请求（与 BR-9 配额探测共享 account_cooldown("quark")）。
		if s.quarkInCooldown(ctx) {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "夸克账号处于风控冷却中，跳过探测"}
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		// 与配额探测共享同一节流器（quarkPacer，读间隔 + 抖动）：两个入口的 /member 请求不重叠。
		if err := s.quarkPacer().Wait(cctx, false); err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "夸克探测节流等待失败：" + err.Error()}
		}
		hc := &http.Client{Timeout: timeout}
		ok, msg, err := quarkProbeFn(cctx, hc, cookie)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "夸克探测失败：" + err.Error()}
		}
		if !ok {
			return health.ProbeResult{Result: health.ResultFailed, Detail: msg}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: msg}
	}
}

func (s *Server) embyAPIProbe(timeout time.Duration) health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		base := strings.TrimRight(strings.TrimSpace(s.cfg.Emby.BaseURL), "/")
		if base == "" {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "未配置 emby.base_url"}
		}
		target := base + "/System/Info/Public"
		apiKey := strings.TrimSpace(s.cfg.Emby.APIKey)
		if apiKey != "" {
			target = base + "/System/Info"
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, target, nil)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "构造请求失败：" + err.Error()}
		}
		if apiKey != "" {
			req.Header.Set("X-Emby-Token", apiKey)
		}
		hc := &http.Client{Timeout: timeout}
		resp, err := hc.Do(req)
		if err != nil {
			return health.ProbeResult{Result: health.ResultFailed, Detail: "Emby API 请求失败：" + err.Error()}
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return health.ProbeResult{Result: health.ResultOK, Detail: fmt.Sprintf("Emby API HTTP %d", resp.StatusCode)}
		}
		return health.ProbeResult{Result: health.ResultFailed, Detail: fmt.Sprintf("Emby API HTTP %d", resp.StatusCode)}
	}
}

func (s *Server) invalidRatioThreshold() float64 {
	if s.cfg.Health.InvalidRatioThreshold > 0 {
		return s.cfg.Health.InvalidRatioThreshold
	}
	if s.cfg.Playback.InvalidAlertRatio > 0 {
		return s.cfg.Playback.InvalidAlertRatio
	}
	return 0.01
}

func (s *Server) invalidRatioProbe() health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		if s.st == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "数据库未初始化"}
		}
		sum, err := s.st.SummarizeStrmLinkHealth(ctx)
		if err != nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "读取链路统计失败：" + err.Error()}
		}
		if sum.Total == 0 {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "暂无已检测链路"}
		}
		threshold := s.invalidRatioThreshold()
		detail := fmt.Sprintf("失效比例 %.2f%%（阈值 %.2f%%，已检测 %d 条，失效 %d 条）",
			sum.Ratio*100, threshold*100, sum.Total, sum.Invalid)
		if sum.Ratio > threshold {
			return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: detail}
	}
}

func (s *Server) transferFailedProbe() health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		if s.st == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "数据库未初始化"}
		}
		tasks, err := s.st.ListTransferTasksByState(ctx, "failed")
		if err != nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "读取转存任务失败：" + err.Error()}
		}
		threshold := s.cfg.Health.FailedTaskThreshold
		if threshold <= 0 {
			threshold = 5
		}
		detail := fmt.Sprintf("失败转存任务 %d 条（阈值 %d）", len(tasks), threshold)
		if len(tasks) > threshold {
			return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: detail}
	}
}

func (s *Server) organizeBacklogProbe() health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		if s.st == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "数据库未初始化"}
		}
		tasks, err := s.st.ListOrganizeTasks(ctx, 500)
		if err != nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "读取整理任务失败：" + err.Error()}
		}
		limitMin := s.cfg.Health.OrganizeStuckMinutes
		if limitMin <= 0 {
			limitMin = 60
		}
		cutoff := time.Now().UTC().Add(-time.Duration(limitMin) * time.Minute)
		stuck := 0
		var oldest time.Time
		for _, t := range tasks {
			switch t.State {
			case organize.StatePending, organize.StateParsing, organize.StateMatching, organize.StateMoving:
			default:
				continue
			}
			created, err := time.Parse(time.RFC3339Nano, t.CreatedAt)
			if err != nil {
				if created, err = time.Parse(time.RFC3339, t.CreatedAt); err != nil {
					continue
				}
			}
			if created.Before(cutoff) {
				stuck++
				if oldest.IsZero() || created.Before(oldest) {
					oldest = created
				}
			}
		}
		if stuck > 0 {
			return health.ProbeResult{
				Result: health.ResultFailed,
				Detail: fmt.Sprintf("待整理滞留 %d 条（超过 %d 分钟），最久等待 %s",
					stuck, limitMin, time.Since(oldest).Round(time.Second)),
			}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: fmt.Sprintf("无待整理滞留（阈值 %d 分钟）", limitMin)}
	}
}

// crossValidateTMDBProbe 把最近一次 TMDB 外部探测与刮削内部状态交叉验证（BR-7.4）。
func (s *Server) crossValidateTMDBProbe() health.Prober {
	return func(ctx context.Context) health.ProbeResult {
		s.healthMu.Lock()
		snap, ok := s.healthResults["tmdb"]
		s.healthMu.Unlock()
		if !ok {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "尚无 TMDB 外部探测结果"}
		}
		if snap.res.Result == health.ResultNoSignal {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "TMDB 外部探测无信号：" + snap.res.Detail}
		}
		var internalOK bool
		switch {
		case s.metadataSuspendedFn != nil:
			internalOK = !s.metadataSuspendedFn()
		case s.metadata != nil:
			internalOK = !s.metadata.Suspended()
		default:
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "刮削服务未启用，无内部任务状态"}
		}
		externalOK := snap.res.Result == health.ResultOK
		internalDetail := fmt.Sprintf("刮削队列 suspended=%v（内部状态，时间 %s）", !internalOK, time.Now().UTC().Format(time.RFC3339))
		externalDetail := fmt.Sprintf("TMDB 外部探测 %s（%s，时间 %s）", snap.res.Result, snap.res.Detail, snap.at.Format(time.RFC3339))
		conflict, detail := health.CrossValidate(internalOK, externalOK, internalDetail, externalDetail)
		if conflict {
			return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: "内部任务状态与外部探测一致：" + externalDetail}
	}
}

// ---------- 应用单元视图 ----------

// healthUnits 聚合应用单元视图（探测历史来自 probe_record；首次失败与持续时长走 BR-7.11）。
func (s *Server) healthUnits(ctx context.Context) []HealthUnitJSON {
	latest := map[string]store.ProbeRecord{}
	latestErr := map[string]store.ProbeRecord{}
	if s.st != nil {
		if recs, err := s.st.LatestProbeRecords(ctx, 500); err == nil {
			for _, r := range recs {
				if _, ok := latest[r.Target]; !ok {
					latest[r.Target] = r
				}
				if r.Result == health.ResultFailed || r.Result == health.ResultTimeout {
					if _, ok := latestErr[r.Target]; !ok {
						latestErr[r.Target] = r
					}
				}
			}
		}
	}
	now := time.Now().UTC()
	since := now.Add(-7 * 24 * time.Hour)
	units := make([]HealthUnitJSON, 0, len(s.healthUnitSpecs))
	for _, spec := range s.healthUnitSpecs {
		u := HealthUnitJSON{Name: spec.Name, Label: spec.Label, Port: spec.Port, Endpoint: spec.Endpoint}
		u.Alive = "unknown"
		if spec.Alive == "" {
			u.Alive = ""
		}
		targets := []string{}
		add := func(target string, set func(string)) {
			if target == "" {
				return
			}
			targets = append(targets, target)
			if r, ok := latest[target]; ok {
				set(r.Result)
				if r.Result == health.ResultNoSignal {
					u.NoSignal = true
				}
				if r.CreatedAt > u.LastProbeAt {
					u.LastProbeAt = r.CreatedAt
				}
			} else {
				set("unknown")
			}
		}
		add(spec.Alive, func(v string) { u.Alive = v })
		add(spec.Function, func(v string) { u.Function = v })
		add(spec.Deep, func(v string) { u.Deep = v })
		// 最近异常原因：最新一次失败/超时记录。
		for _, t := range targets {
			if r, ok := latestErr[t]; ok {
				if r.CreatedAt >= u.FirstFailureAt || u.FirstFailureAt == "" {
					u.LastError = r.Detail
				}
			}
		}
		// BR-7.11：对处于失败状态的目标给出首次失败时间与持续时长。
		for _, t := range targets {
			r, ok := latest[t]
			if !ok || (r.Result != health.ResultFailed && r.Result != health.ResultTimeout) {
				continue
			}
			if s.alerts != nil {
				first, dur, err := s.alerts.FirstFailureAndDuration(ctx, t, since)
				if err == nil && !first.IsZero() {
					u.FirstFailureAt = first.UTC().Format(time.RFC3339)
					u.FailureDuration = dur.Round(time.Second).String()
					u.FirstFailure = health.FormatFirstFailure(first, dur)
					break
				}
			}
		}
		units = append(units, u)
	}
	return units
}

// handleAPIHealthUnits 返回应用单元结构化数据（BR-7.1/7.2/7.11/7.12）。
func (s *Server) handleAPIHealthUnits(w http.ResponseWriter, r *http.Request) {
	units := s.healthUnits(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"units":        units,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	})
}

// ---------- 工具 ----------

// endpointPort 从 URL 或 host:port 解析出可拨号地址与端口。
func endpointPort(raw, defaultScheme string) (addr, port string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if !strings.Contains(raw, "://") {
		if _, p, err := net.SplitHostPort(raw); err == nil {
			return raw, p
		}
		raw = defaultScheme + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", ""
	}
	host := u.Host
	if _, p, err := net.SplitHostPort(host); err == nil {
		return host, p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return host + ":443", "443"
	case "http":
		return host + ":80", "80"
	case "socks5", "socks5h":
		return host + ":1080", "1080"
	}
	return host, ""
}
