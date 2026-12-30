package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

// entryListenAddr 返回对外入口实际监听地址（BR-10.5 暴露面 / 探活用）：
// 优先 gateway.addr（线上 0.0.0.0:8080），留空回退 server.addr（单进程模式）；
// 两者都空时与 config.Default 保持一致回退 127.0.0.1:8080。
func (s *Server) entryListenAddr() string {
	if addr := strings.TrimSpace(s.cfg.Gateway.Addr); addr != "" {
		return addr
	}
	if addr := strings.TrimSpace(s.cfg.Server.Addr); addr != "" {
		return addr
	}
	return "127.0.0.1:8080"
}

// embyNativeAddr 从 emby.base_url 解析 Emby 原生监听地址，缺省 127.0.0.1:8096。
func (s *Server) embyNativeAddr() string {
	raw := strings.TrimSpace(s.cfg.Emby.BaseURL)
	if raw == "" {
		return "127.0.0.1:8096"
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "127.0.0.1:8096"
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port := u.Port()
	if port == "" {
		port = "8096"
	}
	return net.JoinHostPort(host, port)
}

// exposureProbe 对暴露面清单做端口/HTTP 自动探活（BR-10.5，结果并入 BR-7 probe_record）。
// 口径：跳过虚拟条目（如 "entry/emby"）；通配绑定地址折算到本机回环拨号；
// "pandanexus entry" 走 HTTP GET /healthz 校验 200，其余条目走 TCP 连接。
// 任一条目失败 → failed 并列出明细；清单为空或无可探条目 → no_signal（BR-7.12）。
func (s *Server) exposureProbe(timeout time.Duration) health.Prober {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return func(ctx context.Context) health.ProbeResult {
		if s.st == nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "数据库未初始化"}
		}
		items, err := s.st.ListExposureItems(ctx)
		if err != nil {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "读取暴露面清单失败：" + err.Error()}
		}
		if len(items) == 0 {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "暴露面清单为空"}
		}
		checked := 0
		var okParts, failParts []string
		for _, it := range items {
			addr, checkable := exposureCheckableAddr(it.Addr)
			if !checkable {
				continue
			}
			checked++
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				failParts = append(failParts, fmt.Sprintf("%s(%s): 地址非法", it.Service, it.Addr))
				continue
			}
			probeHost := host
			switch host {
			case "", "0.0.0.0":
				probeHost = "127.0.0.1"
			case "::":
				probeHost = "::1"
			}
			dialAddr := net.JoinHostPort(probeHost, port)
			if it.Service == "pandanexus entry" {
				if err := probeExposureHTTP(ctx, dialAddr, timeout); err != nil {
					failParts = append(failParts, fmt.Sprintf("%s(%s): %v", it.Service, it.Addr, err))
				} else {
					okParts = append(okParts, fmt.Sprintf("%s(%s): HTTP /healthz 200", it.Service, it.Addr))
				}
				continue
			}
			d := net.Dialer{Timeout: timeout}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			conn, derr := d.DialContext(cctx, "tcp", dialAddr)
			cancel()
			if derr != nil {
				failParts = append(failParts, fmt.Sprintf("%s(%s): %v", it.Service, it.Addr, derr))
				continue
			}
			_ = conn.Close()
			okParts = append(okParts, fmt.Sprintf("%s(%s): TCP 可连接", it.Service, it.Addr))
		}
		if checked == 0 {
			return health.ProbeResult{Result: health.ResultNoSignal, Detail: "暴露面无端口类条目可探活"}
		}
		detail := strings.Join(append(okParts, failParts...), "; ")
		if len(detail) > 800 {
			detail = detail[:800] + "…"
		}
		if len(failParts) > 0 {
			return health.ProbeResult{Result: health.ResultFailed, Detail: detail}
		}
		return health.ProbeResult{Result: health.ResultOK, Detail: detail}
	}
}

func exposureCheckableAddr(addr string) (string, bool) {
	addr = strings.TrimSpace(addr)
	if addr == "" || strings.Contains(addr, "/") {
		return "", false
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return "", false
	}
	return addr, true
}

func probeExposureHTTP(ctx context.Context, dialAddr string, timeout time.Duration) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+dialAddr+"/healthz", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP /healthz 返回 %d", resp.StatusCode)
	}
	return nil
}

// ---------- 暴露面人工维护 API（BR-10.5） ----------

type exposureAPIItem struct {
	Service       string `json:"service"`
	Addr          string `json:"addr"`
	PublicVisible bool   `json:"public_visible"`
	AuthState     string `json:"auth_state"`
	RiskLevel     string `json:"risk_level"`
}

// handleAPIExposures 返回暴露面清单及最近一次自动探活结果。
func (s *Server) handleAPIExposures(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据库未初始化"})
		return
	}
	items, err := s.st.ListExposureItems(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]exposureAPIItem, 0, len(items))
	for _, it := range items {
		out = append(out, exposureAPIItem{
			Service: it.Service, Addr: it.Addr, PublicVisible: it.PublicVisible,
			AuthState: it.AuthState, RiskLevel: it.RiskLevel,
		})
	}
	resp := map[string]any{"items": out}
	if recs, err := s.st.LatestProbeRecords(r.Context(), 30); err == nil {
		for _, rec := range recs {
			if rec.Target == "exposure" {
				resp["probe"] = map[string]any{
					"result": rec.Result, "detail": rec.Detail,
					"created_at": rec.CreatedAt, "elapsed_ms": rec.ElapsedMS,
				}
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAPIExposureUpsert 人工维护暴露面条目（按 service upsert，幂等）。
func (s *Server) handleAPIExposureUpsert(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据库未初始化"})
		return
	}
	var in exposureAPIItem
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	in.Service = strings.TrimSpace(in.Service)
	in.Addr = strings.TrimSpace(in.Addr)
	if in.Service == "" || in.Addr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service 与 addr 必填"})
		return
	}
	if in.AuthState == "" {
		in.AuthState = "unknown"
	}
	if in.RiskLevel == "" {
		in.RiskLevel = "low"
	}
	if err := s.st.UpsertExposureItem(r.Context(), store.ExposureItem{
		Service: in.Service, Addr: in.Addr, PublicVisible: in.PublicVisible,
		AuthState: in.AuthState, RiskLevel: in.RiskLevel,
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, in)
}
