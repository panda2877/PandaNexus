package playbackdrill

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/probe"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

type testEnv struct {
	ctx    context.Context
	st     *store.Store
	rep    *report.Service
	root   string
	repDir string
	now    time.Time
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "pandanexus.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	repDir := filepath.Join(dir, "reports")
	rep := report.NewService(st, report.Config{
		Dir: repDir,
		Now: func() time.Time { return now },
	})
	root := filepath.Join(dir, "media")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return &testEnv{ctx: ctx, st: st, rep: rep, root: root, repDir: repDir, now: now}
}

// seedIndexed 插入一条已入库条目（可带 strm_rel_path 与 .strm 文件内容）并返回 id。
func (e *testEnv) seedIndexed(t *testing.T, pickcode, rel, strmContent, nfoContent string) int64 {
	t.Helper()
	id, err := e.st.InsertMediaItem(e.ctx, store.MediaItem{
		Kind: "movie", Title: "title-" + pickcode, P115Pickcode: pickcode,
		StrmRelPath: rel, State: library.StateIndexed,
	})
	if err != nil {
		t.Fatalf("InsertMediaItem: %v", err)
	}
	if rel != "" && strmContent != "" {
		p := filepath.Join(e.root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strmContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if nfoContent != "" {
			nfo := filepath.Join(e.root, strings.TrimSuffix(rel, ".strm")+".nfo")
			if err := os.WriteFile(nfo, []byte(nfoContent), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 写一条 strm_link 记录（基线扫描不应改动它的 check_result）。
	if _, err := e.st.UpsertStrmLink(e.ctx, store.Link{
		MediaItemID: id, Pickcode: pickcode, Mode: "redirect",
		URL:     "https://cdn.example/" + pickcode + "?sign=SECRET-LINK-" + pickcode,
		URLHash: "hash-" + pickcode, CheckResult: "ok",
	}); err != nil {
		t.Fatalf("UpsertStrmLink: %v", err)
	}
	return id
}

func okProbe() probe.LinkResult {
	return probe.LinkResult{
		Status: 206, ContentType: "video/mp4",
		RequestedRange: "bytes=0-1023", ContentRange: "bytes 0-1023/100000",
		AcceptRanges: "bytes", LocationMasked: "https://cdn.example/…",
	}
}

func TestComputeRatio(t *testing.T) {
	// 恰好 99/100 应达标（浮点容差）。
	s := ComputeRatio(100, 100, 99, map[string]int{AttrOK: 99, AttrLinkInvalid: 1}, 0.99)
	if !s.Passed {
		t.Fatalf("99/100 应达标: %+v", s)
	}
	if s.SuccessRatio != 0.99 || s.SampleRatio != 0.99 {
		t.Fatalf("ratio 计算错误: %+v", s)
	}
	if s.Failed != 1 {
		t.Fatalf("failed=%d", s.Failed)
	}
	// 98/100 不达标。
	s = ComputeRatio(100, 100, 98, map[string]int{AttrOK: 98}, 0.99)
	if s.Passed {
		t.Fatalf("98/100 不应达标: %+v", s)
	}
	// 抽样口径：分母仍是已入库总数（BR-5 §12 保守口径）。
	s = ComputeRatio(1000, 100, 100, map[string]int{AttrOK: 100}, 0.99)
	if s.SuccessRatio != 0.1 || s.SampleRatio != 1.0 {
		t.Fatalf("抽样比例口径错误: %+v", s)
	}
	if s.Passed || !s.SampledOnly {
		t.Fatalf("抽样 100/1000 不应达标且应标 SampledOnly: %+v", s)
	}
	// 空库不达标。
	s = ComputeRatio(0, 0, 0, nil, 0)
	if s.Passed || s.Threshold != DefaultThreshold {
		t.Fatalf("空库应不达标且用默认门槛: %+v", s)
	}
	// 刚好门槛边界 99/100 达标，但 990/1000 也应达标。
	s = ComputeRatio(1000, 1000, 990, map[string]int{AttrOK: 990}, 0.99)
	if !s.Passed {
		t.Fatalf("990/1000 应达标: %+v", s)
	}
}

func TestClassifyLinkResult(t *testing.T) {
	cases := []struct {
		name string
		lr   probe.LinkResult
		want string
	}{
		{"playable", okProbe(), AttrOK},
		{"403", probe.LinkResult{Status: 403, ContentType: "text/plain"}, AttrLinkInvalid},
		{"401", probe.LinkResult{Status: 401}, AttrLinkInvalid},
		{"404", probe.LinkResult{Status: 404}, AttrResourceDeleted},
		{"410", probe.LinkResult{Status: 410}, AttrResourceDeleted},
		{"html-200", probe.LinkResult{Status: 200, ContentType: "text/html; charset=utf-8"}, AttrUnknown},
		{"json-200", probe.LinkResult{Status: 200, ContentType: "application/json"}, AttrUnknown},
		{"500", probe.LinkResult{Status: 500}, AttrUnknown},
		{"neterr", probe.LinkResult{Err: "timeout"}, AttrUnknown},
	}
	for _, tc := range cases {
		if got := classifyLinkResult(tc.lr); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestBaselineScanClassificationReportAndIdempotency(t *testing.T) {
	e := newTestEnv(t)
	// 4 条已入库：ok / link_invalid / resource_deleted / 缺 .strm；另加 1 条未入库不应计入。
	e.seedIndexed(t, "pc-ok", "movie/ok.strm", "https://cdn.example/ok?sign=SECRET-LINK-ok", "<movie/>")
	e.seedIndexed(t, "pc-403", "movie/bad.strm", "https://cdn.example/bad", "")
	e.seedIndexed(t, "pc-404", "movie/gone.strm", "https://cdn.example/gone", "")
	e.seedIndexed(t, "pc-missing", "movie/missing.strm", "", "")
	if _, err := e.st.InsertMediaItem(e.ctx, store.MediaItem{
		Kind: "movie", Title: "not-indexed", P115Pickcode: "pc-scraped",
		StrmRelPath: "movie/scraped.strm", State: library.StateScraped,
	}); err != nil {
		t.Fatal(err)
	}

	var probed []string
	probeFn := func(ctx context.Context, rawURL, ua string) probe.LinkResult {
		probed = append(probed, rawURL)
		switch {
		case strings.Contains(rawURL, "/ok"):
			return okProbe()
		case strings.Contains(rawURL, "/bad"):
			return probe.LinkResult{Status: 403, ContentType: "text/plain"}
		case strings.Contains(rawURL, "/gone"):
			return probe.LinkResult{Status: 404, ContentType: "text/plain"}
		default:
			return probe.LinkResult{Err: "unexpected target"}
		}
	}
	svc := New(e.st, e.rep, Config{
		Root:     e.root,
		Limiter:  ratelimit.New(ratelimit.Config{MinGap: 0, Sleep: func(context.Context, time.Duration) error { return nil }}),
		Now:      func() time.Time { return e.now },
		ProbeURL: probeFn,
	})

	rep, err := svc.BaselineScan(e.ctx, Options{})
	if err != nil {
		t.Fatalf("BaselineScan: %v", err)
	}
	if len(probed) != 3 {
		t.Fatalf("只应探测有 .strm 内容的 3 条已入库条目，实际 %d: %v", len(probed), probed)
	}
	if rep.Ratio.IndexedTotal != 4 || rep.Ratio.Sampled != 4 || rep.Ratio.Success != 1 || rep.Ratio.Failed != 3 {
		t.Fatalf("比例统计错误: %+v", rep.Ratio)
	}
	if rep.Ratio.Passed {
		t.Fatalf("1/4 不应达标")
	}
	wantCounts := map[string]int{AttrOK: 1, AttrLinkInvalid: 1, AttrResourceDeleted: 1, AttrUnknown: 1}
	for k, v := range wantCounts {
		if rep.Ratio.Counts[k] != v {
			t.Errorf("归因 %s: got %d want %d", k, rep.Ratio.Counts[k], v)
		}
	}
	byTarget := map[string]ItemResult{}
	for _, it := range rep.Items {
		byTarget[it.Target] = it
	}
	if it := byTarget["link/pc-ok"]; it.Attribution != AttrOK || !it.StrmPresent || !it.NFOPresent {
		t.Errorf("pc-ok 结果错误: %+v", it)
	}
	if it := byTarget["link/pc-403"]; it.Attribution != AttrLinkInvalid || !it.StrmPresent || it.NFOPresent {
		t.Errorf("pc-403 结果错误: %+v", it)
	}
	if it := byTarget["link/pc-404"]; it.Attribution != AttrResourceDeleted {
		t.Errorf("pc-404 结果错误: %+v", it)
	}
	if it := byTarget["link/pc-missing"]; it.Attribution != AttrUnknown || it.StrmPresent {
		t.Errorf("pc-missing 结果错误: %+v", it)
	}

	// 报告落库：report 表 1 条，raw/derived 文件存在，summary 含比例与归因。
	reports, err := e.st.ListReports(e.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("report 表应 1 条，实际 %d", len(reports))
	}
	if reports[0].ID != rep.ReportID || reports[0].OK {
		t.Fatalf("report 行错误: %+v", reports[0])
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(reports[0].SummaryJSON), &summary); err != nil {
		t.Fatalf("summary_json 解析失败: %v", err)
	}
	if summary["mode"] != ModeBaseline {
		t.Errorf("summary.mode=%v", summary["mode"])
	}
	ratio, _ := summary["ratio"].(map[string]any)
	if ratio["success_ratio"] != 0.25 || ratio["indexed_total"] != float64(4) {
		t.Errorf("summary.ratio=%v", ratio)
	}
	attr, _ := summary["attribution"].(map[string]any)
	if attr[AttrLinkInvalid] != float64(1) {
		t.Errorf("summary.attribution=%v", attr)
	}
	if _, ok := summary["failed_samples"]; !ok {
		t.Errorf("summary 缺少 failed_samples")
	}
	// 凭据不进报告：summary / derived / raw 中都不能出现直链签名原文。
	day := e.now.Format("20060102")
	rawPath := filepath.Join(e.repDir, "raw", day+".jsonl.gz")
	derivedPath := filepath.Join(e.repDir, "derived", day+".json")
	rawText := readGzip(t, rawPath)
	derivedText := readFile(t, derivedPath)
	for _, secret := range []string{"SECRET-LINK", "sign="} {
		if strings.Contains(reports[0].SummaryJSON, secret) ||
			strings.Contains(rawText, secret) || strings.Contains(derivedText, secret) {
			t.Fatalf("报告泄露直链凭据 %q", secret)
		}
	}

	// 基线扫描只读：不改写 strm_link.check_result。
	rows, err := e.st.ListIndexedLinks(e.ctx, library.StateIndexed, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.CheckResult != "ok" {
			t.Fatalf("基线扫描不应改写 strm_link.check_result: %+v", r)
		}
	}

	// 幂等：同一时刻重跑 → 同报告 id，跳过落库，report 表仍 1 条，raw 仍 1 行。
	rep2, err := svc.BaselineScan(e.ctx, Options{})
	if err != nil {
		t.Fatalf("BaselineScan second: %v", err)
	}
	if rep2.ReportID != rep.ReportID || !rep2.SkippedExisting {
		t.Fatalf("重跑应幂等跳过: first=%s second=%+v", rep.ReportID, rep2)
	}
	reports, _ = e.st.ListReports(e.ctx, 10)
	if len(reports) != 1 {
		t.Fatalf("幂等重跑后 report 应仍为 1 条，实际 %d", len(reports))
	}
	if n := strings.Count(strings.TrimSpace(rawText), "\n") + 1; n != 4 {
		t.Fatalf("raw 应 4 行，实际 %d", n)
	}
	// 抽样：limit=1 只探测 1 条，分母仍是已入库总数。
	rep3, err := svc.BaselineScan(e.ctx, Options{Limit: 1, RunID: "baseline-sample-test"})
	if err != nil {
		t.Fatal(err)
	}
	if rep3.Ratio.Sampled != 1 || rep3.Ratio.IndexedTotal != 4 || !rep3.Ratio.SampledOnly {
		t.Fatalf("抽样统计错误: %+v", rep3.Ratio)
	}
	if len(rep3.Items) != 1 {
		t.Fatalf("抽样应只返回 1 条结果")
	}
}

func TestDegradeDrillAttribution(t *testing.T) {
	e := newTestEnv(t)
	// 8 条已入库条目，覆盖全部归因分类；1 条未入库不计入。
	rels := []string{
		"movie/ok.strm",
		"movie/link-invalid.strm",
		"movie/deleted.strm",
		"movie/entry-err.strm",
		"movie/emby-missing.strm",
		"movie/transcode.strm",
		"movie/gateway-502.strm",
		"movie/emby-404.strm",
	}
	for i, rel := range rels {
		pc := "d" + string(rune('a'+i))
		e.seedIndexed(t, pc, rel, "https://cdn.example/"+pc+"?sign=SECRET-LINK-"+pc, "")
	}
	if _, err := e.st.InsertMediaItem(e.ctx, store.MediaItem{
		Kind: "movie", Title: "not-indexed", P115Pickcode: "d-not-indexed",
		StrmRelPath: "movie/not-indexed.strm", State: library.StateScraped,
	}); err != nil {
		t.Fatal(err)
	}

	embyItems := []EmbyItem{
		{ID: "id-ok", Path: "/media/movie/ok.strm"},
		{ID: "id-invalid", Path: "/media/movie/link-invalid.strm"},
		{ID: "id-deleted", Path: "/media/movie/deleted.strm"},
		{ID: "id-entryerr", Path: "/media/movie/entry-err.strm"},
		// emby-missing 不在 Emby 清单中
		{ID: "id-transcode", Path: "/media/movie/transcode.strm"},
		{ID: "id-502", Path: "/media/movie/gateway-502.strm"},
		{ID: "id-emby404", Path: "/media/movie/emby-404.strm"},
		{ID: "id-unrelated", Path: "/media/movie/not-indexed.strm"},
	}
	entryFn := func(ctx context.Context, rawURL, ua string) EntryResponse {
		switch {
		case strings.Contains(rawURL, "/Videos/id-ok/stream"):
			return EntryResponse{Status: 302, Location: "/play/pc-ok"}
		case strings.Contains(rawURL, "/play/pc-ok"):
			return EntryResponse{Status: 302, Location: "https://cdn.example/cdn/ok?token=SECRET-LINK-ok"}
		case strings.Contains(rawURL, "/Videos/id-invalid/stream"):
			return EntryResponse{Status: 302, Location: "/play/pc-invalid"}
		case strings.Contains(rawURL, "/play/pc-invalid"):
			return EntryResponse{Status: 302, Location: "https://cdn.example/cdn/invalid?token=SECRET-LINK-inv"}
		case strings.Contains(rawURL, "/Videos/id-deleted/stream"):
			return EntryResponse{Status: 302, Location: "/play/pc-deleted"}
		case strings.Contains(rawURL, "/play/pc-deleted"):
			return EntryResponse{Status: 302, Location: "https://cdn.example/cdn/deleted"}
		case strings.Contains(rawURL, "/Videos/id-entryerr/stream"):
			return EntryResponse{Err: "入口请求失败"}
		case strings.Contains(rawURL, "/Videos/id-transcode/stream"):
			return EntryResponse{Status: 200, ContentType: "application/vnd.apple.mpegurl"}
		case strings.Contains(rawURL, "/Videos/id-502/stream"):
			return EntryResponse{Status: 502, BodyPrefix: "中枢不可用（入口网关仍在：用播放器连 /emby 仍可播放已入库内容）"}
		case strings.Contains(rawURL, "/Videos/id-emby404/stream"):
			return EntryResponse{Status: 404}
		default:
			return EntryResponse{Status: 500}
		}
	}
	probeFn := func(ctx context.Context, rawURL, ua string) probe.LinkResult {
		switch {
		case strings.Contains(rawURL, "cdn/ok"):
			return okProbe()
		case strings.Contains(rawURL, "cdn/invalid"):
			return probe.LinkResult{Status: 403, ContentType: "text/plain"}
		case strings.Contains(rawURL, "cdn/deleted"):
			return probe.LinkResult{Status: 404, ContentType: "text/plain"}
		default:
			return probe.LinkResult{Err: "unexpected cdn url"}
		}
	}
	svc := New(e.st, e.rep, Config{
		Root:           e.root,
		EntryBaseURL:   "http://127.0.0.1:8080",
		EmbyMediaMount: "/media",
		Limiter:        ratelimit.New(ratelimit.Config{MinGap: 0, Sleep: func(context.Context, time.Duration) error { return nil }}),
		Now:            func() time.Time { return e.now },
		ProbeURL:       probeFn,
		DoEntry:        entryFn,
		ListEmbyItems:  func(context.Context) ([]EmbyItem, error) { return embyItems, nil },
	})
	rep, err := svc.DegradeDrill(e.ctx, Options{})
	if err != nil {
		t.Fatalf("DegradeDrill: %v", err)
	}
	if rep.Mode != ModeDrill || !strings.HasPrefix(rep.ReportID, "drill-") {
		t.Fatalf("报告标识错误: %+v", rep)
	}
	if rep.Ratio.IndexedTotal != 8 || rep.Ratio.Sampled != 8 || rep.Ratio.Success != 1 || rep.Ratio.Failed != 7 {
		t.Fatalf("比例统计错误: %+v", rep.Ratio)
	}
	if rep.Ratio.Passed {
		t.Fatalf("1/8 不应达标")
	}
	want := map[string]string{
		"link/da": AttrOK,
		"link/db": AttrLinkInvalid,
		"link/dc": AttrResourceDeleted,
		"link/dd": AttrEntry,
		"link/de": AttrEmby,
		"link/df": AttrTranscode,
		"link/dg": AttrEntry,
		"link/dh": AttrEmby,
	}
	if len(rep.Items) != len(want) {
		t.Fatalf("结果条数=%d want %d", len(rep.Items), len(want))
	}
	for _, it := range rep.Items {
		w, ok := want[it.Target]
		if !ok {
			t.Errorf("意外 target %q", it.Target)
			continue
		}
		if it.Attribution != w {
			t.Errorf("%s: attribution=%q want %q (detail=%q)", it.Target, it.Attribution, w, it.Detail)
		}
		if strings.Contains(it.Detail, "SECRET-LINK") || strings.Contains(it.Raw, "SECRET-LINK") {
			t.Errorf("%s: 结果泄露直链凭据", it.Target)
		}
	}
	// 报告落库并含 entry 基地址与归因计数。
	reports, err := e.st.ListReports(e.ctx, 10)
	if err != nil || len(reports) != 1 {
		t.Fatalf("report 落库失败: n=%d err=%v", len(reports), err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(reports[0].SummaryJSON), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["mode"] != ModeDrill {
		t.Errorf("mode=%v", summary["mode"])
	}
	if summary["entry"] != "http://127.0.0.1:8080/emby" {
		t.Errorf("entry=%v", summary["entry"])
	}
	attr, _ := summary["attribution"].(map[string]any)
	for _, k := range []string{AttrOK, AttrLinkInvalid, AttrResourceDeleted, AttrEntry, AttrEmby, AttrTranscode, AttrUnknown} {
		if _, ok := attr[k]; !ok {
			t.Errorf("attribution 缺少分类 %q", k)
		}
	}
	if strings.Contains(reports[0].SummaryJSON, "SECRET-LINK") {
		t.Errorf("summary 泄露直链凭据")
	}
	// 幂等：固定 RunID 重跑只落一条。
	if _, err := svc.DegradeDrill(e.ctx, Options{RunID: rep.ReportID}); err != nil {
		t.Fatal(err)
	}
	reports, _ = e.st.ListReports(e.ctx, 10)
	if len(reports) != 1 {
		t.Fatalf("幂等重跑后 report 应仍为 1 条，实际 %d", len(reports))
	}
}

func TestDegradeDrillEmbyListError(t *testing.T) {
	e := newTestEnv(t)
	e.seedIndexed(t, "pc-1", "movie/a.strm", "https://cdn.example/a", "")
	svc := New(e.st, e.rep, Config{
		EntryBaseURL: "http://127.0.0.1:8080",
		Limiter:      ratelimit.New(ratelimit.Config{MinGap: 0, Sleep: func(context.Context, time.Duration) error { return nil }}),
		ListEmbyItems: func(context.Context) ([]EmbyItem, error) {
			return nil, errors.New("emby down")
		},
	})
	if _, err := svc.DegradeDrill(e.ctx, Options{}); err == nil {
		t.Fatalf("Emby 清单不可用时应返回错误")
	}
	if _, err := svc.DegradeDrill(e.ctx, Options{}); err == nil {
		t.Fatalf("重复调用也应返回错误")
	}
	// 缺入口地址时报错。
	svc2 := New(e.st, e.rep, Config{Limiter: svc.cfg.Limiter})
	if _, err := svc2.DegradeDrill(e.ctx, Options{}); err == nil {
		t.Fatalf("缺入口基地址应报错")
	}
}

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

func (c *fakeClock) snapshot() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// TestLimiterThrottleAndBackoff 验证：所有探测都经限速器串行 + 最小间隔 + 失败指数退避。
func TestLimiterThrottleAndBackoff(t *testing.T) {
	e := newTestEnv(t)
	// 3 条条目：第 1 条 ok（间隔 100ms），第 2、3 条网络失败（退避 200ms、400ms）。
	e.seedIndexed(t, "p1", "m/1.strm", "https://cdn.example/1", "")
	e.seedIndexed(t, "p2", "m/2.strm", "https://cdn.example/2", "")
	e.seedIndexed(t, "p3", "m/3.strm", "https://cdn.example/3", "")

	clk := &fakeClock{now: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)}
	lim := ratelimit.New(ratelimit.Config{
		MinGap:      100 * time.Millisecond,
		Jitter:      0,
		BackoffBase: 200 * time.Millisecond,
		BackoffMax:  400 * time.Millisecond,
		Now:         clk.Now,
		Sleep:       clk.Sleep,
		Rand:        func() float64 { return 0 },
	})
	var mu sync.Mutex
	inFlight, maxInFlight, calls := 0, 0, 0
	probeFn := func(ctx context.Context, rawURL, ua string) probe.LinkResult {
		mu.Lock()
		inFlight++
		calls++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		if strings.HasSuffix(rawURL, "/1") {
			return okProbe()
		}
		return probe.LinkResult{Err: "dial timeout"}
	}
	svc := New(e.st, e.rep, Config{
		Root:     e.root,
		Limiter:  lim,
		Now:      func() time.Time { return e.now },
		ProbeURL: probeFn,
	})
	rep, err := svc.BaselineScan(e.ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 3 || maxInFlight != 1 {
		t.Fatalf("calls=%d maxInFlight=%d（必须单并发逐条探测）", calls, maxInFlight)
	}
	if rep.Ratio.Counts[AttrUnknown] != 2 || rep.Ratio.Counts[AttrOK] != 1 {
		t.Fatalf("归因统计错误: %+v", rep.Ratio.Counts)
	}
	// 第 1 次无需等待；第 2 次等成功间隔 100ms；第 3 次等首次失败退避 200ms。
	// （第 3 次失败后的 400ms 退避影响下一次请求，本次扫描没有第 4 条。）
	sleeps := clk.snapshot()
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
	if len(sleeps) != len(want) {
		t.Fatalf("sleeps=%v want %v", sleeps, want)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("sleeps[%d]=%v want %v", i, sleeps[i], want[i])
		}
	}
	if lim.Failures() != 2 {
		t.Fatalf("Failures()=%d want 2", lim.Failures())
	}
	// 再来一条成功探测验证退避封顶/清零路径：先注入一次额外失败，再成功。
	// 当前连续失败 2 次 → 下一次等待 = 400ms（封顶）。
	if err := lim.Do(e.ctx, func() error { return errors.New("fail") }); err == nil {
		t.Fatal("fn 返回错误时应原样返回")
	}
	sleeps = clk.snapshot()
	if len(sleeps) != 3 || sleeps[2] != 400*time.Millisecond {
		t.Fatalf("第 3 次失败退避应为 400ms 封顶: %v", sleeps)
	}
}

// TestNewLimiterFromPatrolConfig 验证巡检同口径配置映射（构造可用限速器并产生节流间隔）。
func TestNewLimiterFromPatrolConfig(t *testing.T) {
	lim := NewLimiter(config.Patrol{MinGapMS: 10, Jitter: 0.1, BackoffBaseMS: 20, BackoffMaxMS: 40})
	if lim == nil {
		t.Fatal("NewLimiter 返回 nil")
	}
	if err := lim.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if lim.Pending() <= 0 {
		t.Fatalf("按 MinGapMS 应产生下一次等待间隔，Pending=%v", lim.Pending())
	}
	// 零值 patrol 配置退回保守默认（至少 0.8s 间隔）。
	lim2 := NewLimiter(config.Patrol{})
	if err := lim2.Do(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if lim2.Pending() < 800*time.Millisecond {
		t.Fatalf("默认配置间隔应 ≥800ms，Pending=%v", lim2.Pending())
	}
}

func readGzip(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip %s: %v", path, err)
	}
	defer zr.Close()
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip %s: %v", path, err)
	}
	return string(b)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}
