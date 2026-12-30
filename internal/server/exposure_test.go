package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func newExposureTestServer(t *testing.T, cfg config.Config) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(cfg, st, "test"), st
}

// TestSeedExposuresUsesGatewayAddr 验证 BR-10.5 暴露面入口地址优先取 gateway.addr
// （线上 0.0.0.0:8080），而不是中枢内部监听 server.addr（127.0.0.1:8081）。
func TestSeedExposuresUsesGatewayAddr(t *testing.T) {
	cfg := config.Default()
	cfg.Server.Addr = "127.0.0.1:8081"
	cfg.Gateway.Addr = "0.0.0.0:8080"
	cfg.Emby.BaseURL = "http://127.0.0.1:8096"
	s, st := newExposureTestServer(t, cfg)
	if err := s.SeedExposures(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, err := st.ListExposureItems(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]store.ExposureItem{}
	for _, it := range items {
		byName[it.Service] = it
	}
	if e := byName["pandanexus entry"]; e.Addr != "0.0.0.0:8080" || !e.PublicVisible {
		t.Fatalf("entry=%+v want 0.0.0.0:8080 public=true", e)
	}
	if e := byName["emby (via entry /emby)"]; !e.PublicVisible {
		t.Fatalf("emby via entry=%+v want public=true", e)
	}
	if e := byName["emby native"]; e.Addr != "127.0.0.1:8096" || e.PublicVisible {
		t.Fatalf("emby native=%+v want 127.0.0.1:8096 public=false", e)
	}
	if e := byName["ssh"]; e.PublicVisible {
		t.Fatalf("ssh=%+v want public=false", e)
	}

	// gateway.addr 留空 → 回退 server.addr（单进程部署形态）。
	cfg.Gateway.Addr = ""
	s2 := New(cfg, st, "test")
	if err := s2.SeedExposures(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, _ = st.ListExposureItems(t.Context())
	for _, it := range items {
		if it.Service == "pandanexus entry" && (it.Addr != "127.0.0.1:8081" || it.PublicVisible) {
			t.Fatalf("fallback entry=%+v want 127.0.0.1:8081 public=false", it)
		}
	}

	// 两者都空 → 与 config.Default 一致回退 127.0.0.1:8080。
	if got := (&Server{cfg: config.Config{}}).entryListenAddr(); got != "127.0.0.1:8080" {
		t.Fatalf("empty addr got=%q", got)
	}
	if got := (&Server{cfg: config.Config{Emby: config.Emby{BaseURL: "not a url::"}}}).embyNativeAddr(); got != "127.0.0.1:8096" {
		t.Fatalf("bad emby url got=%q", got)
	}
}

func TestExposureProbe(t *testing.T) {
	// HTTP /healthz 200 的入口探活成功。
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer entry.Close()

	// 普通 TCP 端口探活成功。
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := t.Context()
	if err := st.UpsertExposureItem(ctx, store.ExposureItem{
		Service: "pandanexus entry", Addr: entry.Listener.Addr().String(), PublicVisible: true, AuthState: "central-session", RiskLevel: "medium",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertExposureItem(ctx, store.ExposureItem{
		Service: "test tcp", Addr: tcpLn.Addr().String(), PublicVisible: false, AuthState: "none", RiskLevel: "low",
	}); err != nil {
		t.Fatal(err)
	}
	// 虚拟条目（entry/emby）不参与直接端口探测。
	if err := st.UpsertExposureItem(ctx, store.ExposureItem{
		Service: "emby (via entry /emby)", Addr: "entry/emby", PublicVisible: true, AuthState: "emby-native", RiskLevel: "medium",
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{st: st}
	res := s.exposureProbe(time.Second)(ctx)
	if res.Result != health.ResultOK || !strings.Contains(res.Detail, "HTTP /healthz 200") || !strings.Contains(res.Detail, "TCP 可连接") {
		t.Fatalf("probe ok result=%+v", res)
	}

	// 加入一个不可达端口 → failed 并列出具体条目。
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()
	if err := st.UpsertExposureItem(ctx, store.ExposureItem{
		Service: "dead port", Addr: closedAddr, PublicVisible: false, AuthState: "none", RiskLevel: "low",
	}); err != nil {
		t.Fatal(err)
	}
	res = s.exposureProbe(time.Second)(ctx)
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "dead port") {
		t.Fatalf("probe failed result=%+v", res)
	}

	// 清单空 → no_signal（BR-7.12）。
	st2, err := store.Open(filepath.Join(t.TempDir(), "t2.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st2.Close() })
	res = (&Server{st: st2}).exposureProbe(time.Second)(ctx)
	if res.Result != health.ResultNoSignal {
		t.Fatalf("empty probe result=%+v", res)
	}
}

func TestExposuresAPIAndManualUpsert(t *testing.T) {
	s, st := newTestServer(t)
	// 未登录不可访问。
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/exposures", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth code=%d", rec.Code)
	}
	if err := s.SeedExposures(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.auth.CreateAccount(t.Context(), "tester", "password123"); err != nil {
		t.Fatal(err)
	}
	lg := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=password123"))
	lg.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	lrec := httptest.NewRecorder()
	s.Handler().ServeHTTP(lrec, lg)
	if len(lrec.Result().Cookies()) == 0 {
		t.Fatal("login cookie missing")
	}
	cookie := lrec.Result().Cookies()[0]

	get := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/exposures", nil)
		r.AddCookie(cookie)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		return rr
	}
	rec = get()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pandanexus entry") {
		t.Fatalf("get code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 人工维护 upsert。
	body := `{"service":"custom service","addr":"127.0.0.1:9999","public_visible":true,"auth_state":"token","risk_level":"high"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/exposures", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("post code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = get()
	var payload struct {
		Items []exposureAPIItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range payload.Items {
		if it.Service == "custom service" && it.Addr == "127.0.0.1:9999" && it.PublicVisible && it.RiskLevel == "high" {
			found = true
		}
	}
	if !found {
		t.Fatalf("manual upsert missing: %s", rec.Body.String())
	}
	if items, _ := st.ListExposureItems(t.Context()); len(items) < 5 {
		t.Fatalf("items=%d", len(items))
	}

	// 缺少必填字段 → 400。
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/exposures", strings.NewReader(`{"service":"","addr":""}`))
	badReq.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad upsert code=%d", rec.Code)
	}
}

// TestLoginClientIPTrustedProxy 验证登录日志的客户端 IP 与 BR-5 可信代理口径一致：
// 不可信直连忽略伪造的 X-Forwarded-For；可信代理（本机回环）才采信。
func TestLoginClientIPTrustedProxy(t *testing.T) {
	s, st := newTestServer(t)
	if err := s.auth.CreateAccount(t.Context(), "tester", "password123"); err != nil {
		t.Fatal(err)
	}
	post := func(remoteAddr, xff string) {
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=tester&password=wrongpass"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-For", xff)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("login code=%d", rec.Code)
		}
	}

	post("203.0.113.50:54321", "1.2.3.4")
	logs, err := st.ListLoginLogs(t.Context(), 1)
	if err != nil || len(logs) == 0 {
		t.Fatalf("logs=%v err=%v", logs, err)
	}
	if logs[0].IP != "203.0.113.50" {
		t.Fatalf("untrusted XFF accepted: ip=%q want 203.0.113.50", logs[0].IP)
	}

	post("127.0.0.1:55555", "198.51.100.77")
	logs, _ = st.ListLoginLogs(t.Context(), 1)
	if len(logs) == 0 || logs[0].IP != "198.51.100.77" {
		t.Fatalf("trusted proxy XFF not used: logs=%+v", logs)
	}
}

// TestSeedExposuresSSHOverride 验证公网服务器阶段可以通过 exposure.ssh_addr / ssh_public
// 声明实际 SSH 对外地址与可见性（xibei16g：公网 48871 → 本机 22），避免清单把 SSH 写成 0.0.0.0:22。
func TestSeedExposuresSSHOverride(t *testing.T) {
	cfg := config.Default()
	cfg.Server.Addr = "127.0.0.1:8081"
	cfg.Gateway.Addr = "0.0.0.0:8080"
	cfg.Emby.BaseURL = "http://127.0.0.1:8096"
	cfg.Exposure = config.Exposure{SSHAddr: "203.0.113.9:48871", SSHPublic: true}
	s, st := newExposureTestServer(t, cfg)
	if err := s.SeedExposures(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, _ := st.ListExposureItems(t.Context())
	var ssh *store.ExposureItem
	for i := range items {
		if items[i].Service == "ssh" {
			ssh = &items[i]
		}
	}
	if ssh == nil || ssh.Addr != "203.0.113.9:48871" || !ssh.PublicVisible {
		t.Fatalf("ssh=%+v want addr=203.0.113.9:48871 public=true", ssh)
	}
}
