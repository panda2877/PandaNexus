// web.go 页面 handler、视图模型与依赖装配；页面模板位于 webui/pages/（SSR + 原生 JS，无构建链）。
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
	"sort"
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
	s.render(w, r, "login", "", "登录", loginView{Setup: !s.auth.HasAccount(r.Context())})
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
		s.render(w, r, "login", "", "首次设置", loginView{Setup: true, Err: err.Error()})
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
		s.render(w, r, "login", "", "登录", loginView{Err: msg})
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

	LibTotal        int
	LinkChecked     int
	InvalidLinks    int
	PlayableText    string
	LinkWarn        bool
	MiddleCount     int
	ActiveTransfers int
	OrgPending      int
	MetaPending     int
	EnabledSources  int
	SourcesWarn     bool
	InvText         string
	InvOKCount      int
	InvTotalCount   int

	Units      []HealthUnitJSON
	Invariants []invItem
	Alerts     []alertItem
	Recent     []store.RecentMediaItem
	Capacity   []capRow
}

func (s *Server) handleHomePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	ctx := r.Context()
	red := s.cfg.Redacted()
	v := homeView{
		Version: s.version, Uptime: time.Since(s.started).Round(time.Second).String(),
		Addr: s.cfg.Server.Addr, BaseURL: s.cfg.Server.BaseURL,
		DataDir: s.cfg.Data.Dir, MediaRoot: s.cfg.Media.Root,
		HasProxy: red.Proxy.URL != "", HasEmby: red.Emby.BaseURL != "", HasTMDB: red.TMDB.APIKey != "",
		PlayableText: "—", InvText: "—",
	}
	if s.st != nil {
		v.TransferCount, _ = s.st.CountTransferTasks(ctx)
		v.Unmatched, _ = s.st.CountUnmatchedItems(ctx)
		v.MetaMissing, _ = s.st.CountMetadataMissing(ctx)
		v.IndexTasks, _ = s.st.CountLibraryIndexTasks(ctx)
		v.LibTotal, _ = s.st.CountMediaItemsTotal(ctx)

		if tasks, err := s.st.ListTransferTasksByState(ctx, "pending", "running"); err == nil {
			v.ActiveTransfers = len(tasks)
		}
		if m, err := s.st.CountOrganizeTasksByState(ctx); err == nil {
			for _, st := range []string{"pending", "parsing", "matching", "moving"} {
				v.OrgPending += m[st]
			}
		}
		if mts, err := s.st.ListMetadataTasks(ctx, 200); err == nil {
			for _, mt := range mts {
				if mt.State == "pending" {
					v.MetaPending++
				}
			}
		}
		v.MiddleCount = v.ActiveTransfers + v.OrgPending + v.Unmatched

		if srcs, err := s.st.ListSources(ctx); err == nil {
			for _, src := range srcs {
				if src.Enabled {
					v.EnabledSources++
					if src.Status == "failed" || src.Status == "degraded" {
						v.SourcesWarn = true
					}
				}
			}
		}
		if sum, err := s.st.SummarizeStrmLinkHealth(ctx); err == nil {
			v.LinkChecked = sum.Total
			v.InvalidLinks = sum.Counts["link_invalid"] + sum.Counts["resource_deleted"]
			if sum.Total > 0 {
				v.PlayableText = fmt.Sprintf("%.2f%%", (1-sum.Ratio)*100)
			}
			v.LinkWarn = v.InvalidLinks > 0 || sum.Ratio > s.cfg.Playback.InvalidAlertRatio
		}
		if cs, err := s.st.LatestInvariantChecks(ctx, ""); err == nil {
			for _, c := range latestPerInvariant(cs) {
				iv := invItem{Invariant: c.Invariant, Verdict: c.Verdict, FieldPath: c.FieldPath, Value: c.Value, ReadAt: c.ReadAt}
				v.Invariants = append(v.Invariants, iv)
				v.InvTotalCount++
				if c.Verdict == "ok" {
					v.InvOKCount++
				}
			}
			if v.InvTotalCount > 0 {
				v.InvText = fmt.Sprintf("%d/%d", v.InvOKCount, v.InvTotalCount)
			}
		}
		if as, err := s.st.ListAlertStates(ctx, "open"); err == nil {
			for _, a := range as {
				if len(v.Alerts) >= 6 {
					break
				}
				v.Alerts = append(v.Alerts, alertItem{Level: a.Level, State: a.State, Title: a.Title, Detail: a.Detail, FirstSeenAt: a.FirstSeenAt, ResolvedAt: a.ResolvedAt})
			}
		}
		if rows, err := s.st.ListRecentMediaItems(ctx, 6); err == nil {
			v.Recent = rows
		}
		v.Units = s.healthUnits(ctx)
		if len(v.Units) > 8 {
			v.Units = v.Units[:8]
		}
		v.Capacity = s.capacityViews(ctx)
	}
	s.render(w, r, "home", "home", "总览", v)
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
	s.render(w, r, "transfers", "transfers", "转存", v)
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
		s.render(w, r, "transfers", "transfers", "转存", transfersView{TargetDir: targetDir, Err: err.Error()})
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
			for _, c := range latestPerInvariant(cs) {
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
	s.render(w, r, "health", "health", "健康", v)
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
	s.render(w, r, "onboard", "onboard", "客户端接入", v)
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
	s.render(w, r, "reports", "reports", "报告", v)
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
	ext := "md"
	if strings.EqualFold(format, "json") {
		ext = "json"
	}
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	filename := "pandanexus-report-" + digits(from) + "-" + digits(to) + "." + ext
	// 页面「导出」按钮触发浏览器文件下载；API 路径由 handleAPIReportExport 直接输出原文。
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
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
			PerSourceTimeout:   time.Duration(s.cfg.Search.TimeoutSec) * time.Second,
			AnimeSourceTimeout: time.Duration(s.cfg.Search.AnimeTimeoutSec) * time.Second,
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

// latestPerInvariant 从按 id DESC 排序的最近历史校验记录中每个不变量只取最新一条，按 INV 名稳定排序（INV-1..4）。
func latestPerInvariant(cs []store.InvariantCheck) []store.InvariantCheck {
	seen := map[string]bool{}
	out := make([]store.InvariantCheck, 0, 4)
	for _, c := range cs {
		key := c.Invariant
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Invariant < out[j].Invariant })
	return out
}
