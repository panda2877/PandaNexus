package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/store"
)

func TestTCPProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	res := tcpProbe(addr, 2*time.Second)(context.Background())
	if res.Result != health.ResultOK {
		t.Errorf("open port probe=%+v", res)
	}
	if res := tcpProbe("", time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("empty addr probe=%+v", res)
	}
	ln.Close()
	res = tcpProbe(addr, 500*time.Millisecond)(context.Background())
	if res.Result != health.ResultFailed {
		t.Errorf("closed port probe=%+v", res)
	}
}

func TestTMDBProbe(t *testing.T) {
	s, _ := newTestServer(t)
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/configuration" {
			t.Errorf("path=%s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer okSrv.Close()
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer badSrv.Close()

	s.cfg.TMDB.APIKey = ""
	s.cfg.TMDB.BaseURL = okSrv.URL
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("missing key probe=%+v", res)
	}
	s.cfg.TMDB.APIKey = "test-key"
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("ok probe=%+v", res)
	}
	s.cfg.TMDB.BaseURL = badSrv.URL
	if res := s.tmdbProbe(http.DefaultClient, nil, time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("bad probe=%+v", res)
	}
	if res := s.tmdbProbe(nil, context.DeadlineExceeded, time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("client err probe=%+v", res)
	}
}

func TestEmbyAPIProbe(t *testing.T) {
	s, _ := newTestServer(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/System/Info" {
			if r.Header.Get("X-Emby-Token") != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ServerName":"x"}`))
	}))
	defer ts.Close()

	s.cfg.Emby.BaseURL = ""
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no base url probe=%+v", res)
	}
	s.cfg.Emby.BaseURL = ts.URL
	s.cfg.Emby.APIKey = ""
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("public endpoint probe=%+v", res)
	}
	s.cfg.Emby.APIKey = "wrong"
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("bad token probe=%+v", res)
	}
	s.cfg.Emby.APIKey = "tok"
	if res := s.embyAPIProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("token endpoint probe=%+v", res)
	}
}

func TestQuarkProbeInjectable(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Netdisk.QuarkCookie = ""
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no cookie probe=%+v", res)
	}
	s.cfg.Netdisk.QuarkCookie = "c=1"
	orig := quarkProbeFn
	defer func() { quarkProbeFn = orig }()
	quarkProbeFn = func(ctx context.Context, hc *http.Client, cookie string) (bool, string, error) {
		if cookie != "c=1" {
			t.Errorf("cookie=%s", cookie)
		}
		return true, "夸克接口可用", nil
	}
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultOK {
		t.Errorf("ok probe=%+v", res)
	}
	quarkProbeFn = func(ctx context.Context, hc *http.Client, cookie string) (bool, string, error) {
		return false, "HTTP 401", nil
	}
	if res := s.quarkProbe(time.Second)(context.Background()); res.Result != health.ResultFailed {
		t.Errorf("failed probe=%+v", res)
	}
}

func TestP115ProbeNoSignalWithoutCookie(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Netdisk.P115Cookie = ""
	if res := s.p115Probe(time.Second)(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no cookie probe=%+v", res)
	}
}

func TestCrossValidateProbe(t *testing.T) {
	s, _ := newTestServer(t)
	probe := s.crossValidateTMDBProbe()
	// 尚无外部探测结果 → no_signal。
	if res := probe(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no snapshot probe=%+v", res)
	}
	s.healthResults["tmdb"] = healthProbeSnapshot{
		res: health.ProbeResult{Target: "tmdb", Result: health.ResultOK, Detail: "HTTP 200"},
		at:  time.Now().UTC(),
	}
	// 无内部状态 → no_signal。
	savedMeta := s.metadata
	s.metadata = nil
	if res := probe(context.Background()); res.Result != health.ResultNoSignal {
		t.Errorf("no metadata probe=%+v", res)
	}
	s.metadata = savedMeta
	// 外部 ok 但内部刮削挂起 → 矛盾，failed。
	s.metadataSuspendedFn = func() bool { return true }
	res := probe(context.Background())
	if res.Result != health.ResultFailed || !strings.Contains(res.Detail, "内部任务异常") {
		t.Errorf("conflict probe=%+v", res)
	}
	// 两边一致 ok。
	s.metadataSuspendedFn = func() bool { return false }
	if res := probe(context.Background()); res.Result != health.ResultOK {
		t.Errorf("consistent probe=%+v", res)
	}
	// 外部失败 + 内部挂起 → 一致（都不可用）。
	s.healthResults["tmdb"] = healthProbeSnapshot{
		res: health.ProbeResult{Target: "tmdb", Result: health.ResultFailed, Detail: "timeout"},
		at:  time.Now().UTC(),
	}
	s.metadataSuspendedFn = func() bool { return true }
	if res := probe(context.Background()); res.Result != health.ResultOK {
		t.Errorf("both down probe=%+v", res)
	}
}

func TestHealthUnitsAPIAndPage(t *testing.T) {
	s, st := newTestServer(t)
	ctx := context.Background()
	// 中枢正常；Emby 存活失败两次；夸克无信号。
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "central", Kind: health.KindAlive, Result: health.ResultOK, Detail: "db ok", ElapsedMS: 3})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "emby", Kind: health.KindAlive, Result: health.ResultFailed, Detail: "connection refused", ElapsedMS: 5})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "emby", Kind: health.KindAlive, Result: health.ResultFailed, Detail: "connection refused again", ElapsedMS: 5})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "quark", Kind: health.KindFunction, Result: health.ResultNoSignal, Detail: "未绑定夸克凭据"})
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{Target: "cross_validate_tmdb", Kind: health.KindDeep, Result: health.ResultFailed, Detail: "外部探测 ok 但内部任务失败（矛盾）"})

	do := login(t, s)
	rec := do(http.MethodGet, "/api/v1/health/units")
	if rec.Code != http.StatusOK {
		t.Fatalf("units api code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Units []HealthUnitJSON `json:"units"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byName := map[string]HealthUnitJSON{}
	for _, u := range resp.Units {
		byName[u.Name] = u
	}
	if len(resp.Units) < 8 {
		t.Fatalf("expected unit list, got %d", len(resp.Units))
	}
	central := byName["central"]
	if central.Alive != health.ResultOK || central.LastProbeAt == "" {
		t.Errorf("central=%+v", central)
	}
	emby := byName["emby"]
	if emby.Alive != health.ResultFailed {
		t.Errorf("emby=%+v", emby)
	}
	if emby.LastError != "connection refused again" {
		t.Errorf("emby last error=%q", emby.LastError)
	}
	if emby.FirstFailure == "" || emby.FirstFailureAt == "" || emby.FailureDuration == "" {
		t.Errorf("emby first failure fields missing: %+v", emby)
	}
	quark := byName["quark"]
	if quark.Function != health.ResultNoSignal || !quark.NoSignal {
		t.Errorf("quark=%+v", quark)
	}
	cross := byName["cross_validate_tmdb"]
	if cross.Deep != health.ResultFailed || !strings.Contains(cross.LastError, "矛盾") {
		t.Errorf("cross=%+v", cross)
	}

	page := do(http.MethodGet, "/health")
	if page.Code != http.StatusOK {
		t.Fatalf("health page code=%d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"应用单元", "中枢自身", "Emby", "无信号", "/api/v1/health/units"} {
		if !strings.Contains(body, want) {
			t.Errorf("health page missing %q", want)
		}
	}

	// 未登录访问被重定向到登录页。
	anon := httptest.NewRecorder()
	s.Handler().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/api/v1/health/units", nil))
	if anon.Code != http.StatusSeeOther && anon.Code != http.StatusUnauthorized {
		t.Errorf("anon code=%d", anon.Code)
	}
}

func TestEndpointPort(t *testing.T) {
	cases := []struct {
		raw, scheme, addr, port string
	}{
		{"127.0.0.1:8080", "http", "127.0.0.1:8080", "8080"},
		{":8080", "http", ":8080", "8080"},
		{"http://127.0.0.1:8096", "http", "127.0.0.1:8096", "8096"},
		{"socks5://127.0.0.1:7890", "socks5", "127.0.0.1:7890", "7890"},
		{"http://127.0.0.1:9090", "http", "127.0.0.1:9090", "9090"},
		{"https://emby.example.com", "http", "emby.example.com:443", "443"},
		{"", "http", "", ""},
	}
	for _, c := range cases {
		addr, port := endpointPort(c.raw, c.scheme)
		if addr != c.addr || port != c.port {
			t.Errorf("endpointPort(%q)=%q,%q want %q,%q", c.raw, addr, port, c.addr, c.port)
		}
	}
}

func TestHealthLoopSpecsRegistered(t *testing.T) {
	s, _ := newTestServer(t)
	loop := s.HealthLoop()
	if loop == nil {
		t.Fatal("health loop not constructed")
	}
	names := map[string]bool{}
	for _, sp := range loop.Specs() {
		names[sp.Name] = true
	}
	for _, want := range []string{"central", "emby", "proxy", "mihomo", "tmdb", "p115", "quark", "emby_api", "invalid_ratio", "transfer_failed", "organize_backlog", "cross_validate_tmdb"} {
		if !names[want] {
			t.Errorf("missing probe spec %q", want)
		}
	}
	if s.Alerts() == nil {
		t.Error("shared alert manager should be non-nil")
	}
}
