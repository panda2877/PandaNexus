package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pandanexus/internal/capacity"
	"pandanexus/internal/store"
)

func seedCapacitySnapshots(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	rows := []store.CapacitySnapshot{
		{Target: capacity.Target115, Total: 4 << 30, Used: 1 << 30, Free: 3 << 30, Source: "quota_api", Signal: capacity.SignalOK},
		{Target: capacity.TargetQuark, Signal: capacity.SignalNoSignal, Source: "quota_api", Detail: "配额读不到（无信号源）: boom"},
		{Target: capacity.TargetDisk, Total: 100 << 30, Used: 85 << 30, Free: 15 << 30, Source: "statfs:/data", Signal: capacity.SignalOK, Detail: "写入余量 15.0 GiB"},
		{Target: capacity.TargetIndex, Total: 2 << 20, Used: 2 << 20, Source: "media_walk", Signal: capacity.SignalOK, Detail: "文件 3 个，strm 1 个，占用 2.0 MiB"},
	}
	for _, r := range rows {
		if err := st.InsertCapacitySnapshot(ctx, r); err != nil {
			t.Fatalf("insert snapshot %s: %v", r.Target, err)
		}
	}
}

func TestCapacityAPIAndPageAuth(t *testing.T) {
	s, st := newTestServer(t)
	seedCapacitySnapshots(t, st)

	// 未登录：API 401，页面 303 → /login
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/capacity", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/v1/capacity unauthed code=%d want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/capacity", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("/capacity unauthed code=%d loc=%q want 303 /login", rec.Code, rec.Header().Get("Location"))
	}

	do := login(t, s)

	// 登录后 API：四目标 + 结构完整 + no_signal 标记
	rec = do(http.MethodGet, "/api/v1/capacity")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/v1/capacity code=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Items []CapacityJSON `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode capacity api: %v body=%s", err, rec.Body.String())
	}
	if len(payload.Items) != 4 {
		t.Fatalf("items=%d want 4", len(payload.Items))
	}
	byTarget := map[string]CapacityJSON{}
	for _, it := range payload.Items {
		byTarget[it.Target] = it
	}
	for _, target := range []string{capacity.Target115, capacity.TargetQuark, capacity.TargetDisk, capacity.TargetIndex} {
		if _, ok := byTarget[target]; !ok {
			t.Fatalf("missing target %s in api", target)
		}
	}
	d := byTarget[capacity.TargetDisk]
	if d.TotalHuman != "100.0 GiB" || d.UsedHuman != "85.0 GiB" || d.FreeHuman != "15.0 GiB" {
		t.Errorf("disk human bytes=%+v", d)
	}
	if d.UsedPercent < 84.9 || d.UsedPercent > 85.1 || d.Source != "statfs:/data" || d.CapturedAt == "" || d.CapturedAtLocal == "" {
		t.Errorf("disk item fields=%+v", d)
	}
	if d.PercentText != "85.0%" {
		// PercentText 仅用于页面渲染，不进 JSON；API 侧看 used_percent。
		t.Logf("disk percent text=%q (page-only field)", d.PercentText)
	}
	q := byTarget[capacity.TargetQuark]
	if !q.NoSignal || q.Signal != capacity.SignalNoSignal || !strings.Contains(q.Detail, "无信号源") {
		t.Errorf("quark no_signal item=%+v", q)
	}

	// 登录后页面：四目标中文标签 + 无信号源文案，不渲染 0
	rec = do(http.MethodGet, "/capacity")
	if rec.Code != http.StatusOK {
		t.Fatalf("/capacity code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"115 配额", "夸克配额", "宿主磁盘", "媒体库索引", "无信号源", "配额读不到", "statfs:/data", "85.0%"} {
		if !strings.Contains(body, want) {
			t.Errorf("/capacity missing %q", want)
		}
	}
	if !strings.Contains(body, `href="/capacity"`) {
		t.Errorf("/capacity missing nav entry")
	}
	// 夸克块（no_signal）不得显示 0 值
	start := strings.Index(body, "夸克配额")
	if start < 0 {
		t.Fatalf("quark label not found")
	}
	rest := body[start:]
	end := strings.Index(rest, "</div>")
	if end < 0 {
		t.Fatalf("quark block end not found")
	}
	quarkBlock := rest[:end]
	if strings.Contains(quarkBlock, "0 B") || strings.Contains(quarkBlock, "0.0%") {
		t.Errorf("no_signal block shows zero values: %s", quarkBlock)
	}
}

func TestCapacityPageEmptyAndHealthCard(t *testing.T) {
	s, st := newTestServer(t)
	do := login(t, s)

	// 无快照 → 暂无容量快照
	rec := do(http.MethodGet, "/capacity")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "暂无容量快照") {
		t.Fatalf("/capacity empty code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/capacity")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items": []`) {
		t.Fatalf("/api/v1/capacity empty code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 有快照 → /health 容量卡片人类可读 + 来源 + 采集时间 + 无信号源
	seedCapacitySnapshots(t, st)
	rec = do(http.MethodGet, "/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("/health code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"容量（BR-9）", "100.0 GiB", "无信号源", "statfs:/data", `href="/capacity"`} {
		if !strings.Contains(body, want) {
			t.Errorf("/health card missing %q", want)
		}
	}
}

func TestHumanizeBytes(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1024 * 1024, "1.0 MiB"},
		{3 << 30, "3.0 GiB"},
	}
	for _, c := range cases {
		if got := humanizeBytes(c.n); got != c.want {
			t.Errorf("humanizeBytes(%d)=%q want %q", c.n, got, c.want)
		}
	}
}
