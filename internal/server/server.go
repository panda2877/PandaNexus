// Package server 是中枢的 HTTP 入口（SSR + REST API）。
// 方案依据：docs/tech/architecture.md §2/§3（单端口 + 路径分流；SSR 无前端构建链）
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/store"
)

// Server 是中枢 HTTP 服务。
type Server struct {
	cfg     config.Config
	st      *store.Store
	version string
	started time.Time
	mux     *http.ServeMux
}

// New 构造服务并注册路由。
func New(cfg config.Config, st *store.Store, version string) *Server {
	s := &Server{
		cfg: cfg, st: st, version: version, started: time.Now(),
		mux: http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/v1/health", s.handleAPIHealth)
	s.mux.HandleFunc("GET /api/v1/config", s.handleAPIConfig)
	s.mux.HandleFunc("GET /api/v1/version", s.handleAPIVersion)
	s.mux.HandleFunc("GET /", s.handleHome)
	return s
}

// Handler 返回 http.Handler（测试用）。
func (s *Server) Handler() http.Handler { return s.mux }

// Run 启动 HTTP 服务并优雅关闭。
func (s *Server) Run(ctx context.Context, addr string) error {
	if addr == "" {
		addr = s.cfg.Server.Addr
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

type healthResponse struct {
	Status        string            `json:"status"`
	Version       string            `json:"version"`
	UptimeSeconds int64             `json:"uptime_seconds"`
	Time          string            `json:"time"`
	DB            string            `json:"db"`
	Checks        map[string]string `json:"checks"`
}

func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	resp := healthResponse{
		Status:        "ok",
		Version:       s.version,
		UptimeSeconds: int64(time.Since(s.started).Seconds()),
		Time:          time.Now().UTC().Format(time.RFC3339),
		DB:            "ok",
		Checks: map[string]string{
			"db":    "ok",
			"media": "configured",
		},
	}
	if s.st != nil {
		if _, err := s.st.CountLibraryIndexTasks(r.Context()); err != nil {
			resp.Status = "degraded"
			resp.DB = "error: " + err.Error()
			resp.Checks["db"] = "error"
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAPIConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Redacted())
}

func (s *Server) handleAPIVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.version})
}

type homeData struct {
	Version   string
	Addr      string
	DataDir   string
	MediaRoot string
	Uptime    string
	BaseURL   string
	HasProxy  bool
	HasEmby   bool
	HasTMDB   bool
}

var homeTpl = template.Must(template.New("home").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>PandaNexus 中枢</title>
<style>
  :root { color-scheme: light dark; }
  body { font-family: -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; margin: 0; padding: 32px; line-height: 1.6; }
  main { max-width: 720px; margin: 0 auto; }
  h1 { margin: 0 0 4px; font-size: 22px; }
  .sub { opacity: .65; font-size: 13px; margin-bottom: 24px; }
  table { border-collapse: collapse; width: 100%; font-size: 14px; }
  td { padding: 6px 0; border-bottom: 1px solid rgba(127,127,127,.25); vertical-align: top; }
  td:first-child { width: 160px; opacity: .65; }
  code { font-size: 12px; padding: 1px 5px; border-radius: 4px; background: rgba(127,127,127,.18); }
  a { color: inherit; }
</style>
</head>
<body>
<main>
  <h1>PandaNexus 中枢</h1>
  <div class="sub">v{{.Version}} · 运行 {{.Uptime}}</div>
  <table>
    <tr><td>监听</td><td><code>{{.Addr}}</code>{{if .BaseURL}} · 对外 <code>{{.BaseURL}}</code>{{end}}</td></tr>
    <tr><td>数据目录</td><td><code>{{.DataDir}}</code></td></tr>
    <tr><td>媒体库根</td><td><code>{{.MediaRoot}}</code></td></tr>
    <tr><td>出网代理</td><td>{{if .HasProxy}}已配置{{else}}未配置{{end}}</td></tr>
    <tr><td>Emby</td><td>{{if .HasEmby}}已配置{{else}}未配置{{end}}</td></tr>
    <tr><td>TMDB</td><td>{{if .HasTMDB}}已配置{{else}}未配置{{end}}</td></tr>
    <tr><td>健康检查</td><td><a href="/api/v1/health">/api/v1/health</a></td></tr>
    <tr><td>脱敏配置</td><td><a href="/api/v1/config">/api/v1/config</a></td></tr>
  </table>
  <p style="margin-top:28px;font-size:13px;opacity:.6">中枢：搜盘 → 转存 → 整理 → 刮削 → .strm 入库 → Emby 302 播放；播放流量不经过中枢。</p>
</main>
</body>
</html>`))

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	red := s.cfg.Redacted()
	data := homeData{
		Version:   s.version,
		Addr:      s.cfg.Server.Addr,
		DataDir:   s.cfg.Data.Dir,
		MediaRoot: s.cfg.Media.Root,
		Uptime:    time.Since(s.started).Round(time.Second).String(),
		BaseURL:   s.cfg.Server.BaseURL,
		HasProxy:  red.Proxy.URL != "",
		HasEmby:   red.Emby.BaseURL != "",
		HasTMDB:   red.TMDB.APIKey != "",
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := homeTpl.Execute(w, data); err != nil {
		http.Error(w, fmt.Sprintf("template: %v", err), http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
