package report

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

func newTestServiceStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "report-test.db"))
	if err != nil {
		t.Fatalf("打开临时库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移临时库失败: %v", err)
	}
	return st, ctx
}

// writeDayFile 在 dir/kind/ 下写一个按天档文件（内容 size 字节，不要求是合法 gzip/json——清理只看文件与大小）。
func writeDayFile(t *testing.T, dir, kind, day, ext string, size int) string {
	t.Helper()
	p := filepath.Join(dir, kind, day+ext)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), size), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// seedReportDay 写某一天的 report 主记录与 raw/derived 两条 artifact 行（并落地对应文件）。
func seedReportDay(t *testing.T, ctx context.Context, st *store.Store, dir, day string, rawSize, derivedSize int) {
	t.Helper()
	rawPath := writeDayFile(t, dir, "raw", day, ".jsonl.gz", rawSize)
	derivedPath := writeDayFile(t, dir, "derived", day, ".json", derivedSize)
	startedAt := day[0:4] + "-" + day[4:6] + "-" + day[6:8] + "T12:00:00Z"
	id := "r-" + day
	if err := st.InsertReport(ctx, store.Report{ID: id, StartedAt: startedAt, OK: true, SummaryJSON: "{}"}); err != nil {
		t.Fatalf("InsertReport(%s): %v", id, err)
	}
	if err := st.InsertReportArtifact(ctx, id, day, "raw", rawPath, int64(rawSize)); err != nil {
		t.Fatalf("InsertReportArtifact raw(%s): %v", day, err)
	}
	if err := st.InsertReportArtifact(ctx, id, day, "derived", derivedPath, int64(derivedSize)); err != nil {
		t.Fatalf("InsertReportArtifact derived(%s): %v", day, err)
	}
}

func artifactCount(t *testing.T, ctx context.Context, st *store.Store, day, kind string) int {
	t.Helper()
	arts, err := st.ListReportArtifacts(ctx, day, kind, 100)
	if err != nil {
		t.Fatalf("ListReportArtifacts(%s,%s): %v", day, kind, err)
	}
	return len(arts)
}

func hasReport(t *testing.T, ctx context.Context, st *store.Store, id string) bool {
	t.Helper()
	reps, err := st.ListReports(ctx, 200)
	if err != nil {
		t.Fatalf("ListReports: %v", err)
	}
	for _, r := range reps {
		if r.ID == id {
			return true
		}
	}
	return false
}

// TestNewServiceRetentionSemantics 覆盖 Config 的 0=默认 / <0=关闭 语义。
func TestNewServiceRetentionSemantics(t *testing.T) {
	s := NewService(nil, Config{})
	if s.cfg.RawRetention != 7*24*time.Hour || s.cfg.SumRetention != 90*24*time.Hour || s.cfg.MaxBytes != 200<<20 {
		t.Fatalf("零值应回填默认 7d/90d/200MB，得到 %v/%v/%d", s.cfg.RawRetention, s.cfg.SumRetention, s.cfg.MaxBytes)
	}
	off := NewService(nil, Config{RawRetention: -1, SumRetention: -1, MaxBytes: -1})
	if off.cfg.RawRetention != -1 || off.cfg.SumRetention != -1 || off.cfg.MaxBytes != -1 {
		t.Fatalf("负值应保留为「关闭」，得到 %v/%v/%d", off.cfg.RawRetention, off.cfg.SumRetention, off.cfg.MaxBytes)
	}
}

// TestEnforceRetentionCleansFilesAndRows 覆盖 BR-11 留存：
// raw 过期（>7 天）删 raw 文件与 raw artifact 行，但同日 derived 摘要与 report 主记录（90 天内）保留；
// 摘要过期（>90 天）删 derived 文件、derived artifact 行与 report 主记录；
// 保留期内文件与 DB 行不动；当前生效策略落 retention_policy。
func TestEnforceRetentionCleansFilesAndRows(t *testing.T) {
	st, ctx := newTestServiceStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	svc := NewService(st, Config{
		Dir: dir, RawRetention: 7 * 24 * time.Hour, SumRetention: 90 * 24 * time.Hour, MaxBytes: 200 << 20,
		Now: func() time.Time { return now },
	})
	dayRawOld := now.AddDate(0, 0, -10).Format("20060102")  // raw 过期，摘要未过期
	daySumOld := now.AddDate(0, 0, -100).Format("20060102") // 两层都过期
	dayNew := now.AddDate(0, 0, -1).Format("20060102")      // 都在保留期
	for _, d := range []string{dayRawOld, daySumOld, dayNew} {
		seedReportDay(t, ctx, st, dir, d, 64, 32)
	}

	if err := svc.EnforceRetention(ctx); err != nil {
		t.Fatalf("EnforceRetention: %v", err)
	}

	// 文件层
	if fileExists(filepath.Join(dir, "raw", dayRawOld+".jsonl.gz")) {
		t.Errorf("raw 过期文件应删除: %s", dayRawOld)
	}
	if !fileExists(filepath.Join(dir, "derived", dayRawOld+".json")) {
		t.Errorf("derived 摘要仍在保留期，应保留: %s", dayRawOld)
	}
	if fileExists(filepath.Join(dir, "raw", daySumOld+".jsonl.gz")) || fileExists(filepath.Join(dir, "derived", daySumOld+".json")) {
		t.Errorf("两层都过期的文件应删除: %s", daySumOld)
	}
	if !fileExists(filepath.Join(dir, "raw", dayNew+".jsonl.gz")) || !fileExists(filepath.Join(dir, "derived", dayNew+".json")) {
		t.Errorf("保留期内文件应保留: %s", dayNew)
	}

	// DB 层：report_artifact 按层对齐，report 主记录跟摘要同生命周期。
	if artifactCount(t, ctx, st, dayRawOld, "raw") != 0 {
		t.Errorf("raw 过期 artifact 行应删除: %s", dayRawOld)
	}
	if artifactCount(t, ctx, st, dayRawOld, "derived") != 1 {
		t.Errorf("derived 保留期 artifact 行不应删: %s", dayRawOld)
	}
	if !hasReport(t, ctx, st, "r-"+dayRawOld) {
		t.Errorf("摘要仍在保留期，report 主记录不应删: %s", dayRawOld)
	}
	if artifactCount(t, ctx, st, daySumOld, "raw") != 0 || artifactCount(t, ctx, st, daySumOld, "derived") != 0 {
		t.Errorf("两层都过期的 artifact 行应删除: %s", daySumOld)
	}
	if hasReport(t, ctx, st, "r-"+daySumOld) {
		t.Errorf("摘要过期后 report 主记录应删除: %s", daySumOld)
	}
	if artifactCount(t, ctx, st, dayNew, "raw") != 1 || artifactCount(t, ctx, st, dayNew, "derived") != 1 || !hasReport(t, ctx, st, "r-"+dayNew) {
		t.Errorf("保留期内 DB 行应保留: %s", dayNew)
	}

	// retention_policy 落当前生效策略
	pol, err := st.GetRetentionPolicy(ctx, "report")
	if err != nil {
		t.Fatalf("GetRetentionPolicy(report): %v", err)
	}
	if pol.RawDays != 7 || pol.SummaryDays != 90 || pol.MaxBytes != 200<<20 {
		t.Errorf("retention_policy 落库值不对: %+v", pol)
	}
}

// TestEnforceRetentionMaxBytesDeletesOldestDay 覆盖总量上限：
// 超限时按最旧一天优先删档（同日 raw 先于 derived），删文件同步删 artifact 行，删 derived 档同时删当天 report 主记录。
func TestEnforceRetentionMaxBytesDeletesOldestDay(t *testing.T) {
	st, ctx := newTestServiceStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	svc := NewService(st, Config{
		Dir: dir, RawRetention: -1, SumRetention: -1, MaxBytes: 250,
		Now: func() time.Time { return now },
	})
	d1 := now.AddDate(0, 0, -9).Format("20060102")
	d2 := now.AddDate(0, 0, -8).Format("20060102")
	d3 := now.AddDate(0, 0, -7).Format("20060102")
	for _, d := range []string{d1, d2, d3} {
		seedReportDay(t, ctx, st, dir, d, 100, 50) // 每天 150 字节，总计 450
	}

	if err := svc.EnforceRetention(ctx); err != nil {
		t.Fatalf("EnforceRetention: %v", err)
	}
	// 期望：删 d1 raw(100) → 350，删 d1 derived(50) → 300，删 d2 raw(100) → 200（<=250 停）。
	if fileExists(filepath.Join(dir, "raw", d1+".jsonl.gz")) || fileExists(filepath.Join(dir, "derived", d1+".json")) {
		t.Errorf("最旧一天应被整档删除: %s", d1)
	}
	if fileExists(filepath.Join(dir, "raw", d2+".jsonl.gz")) {
		t.Errorf("d2 raw 应被删: %s", d2)
	}
	if !fileExists(filepath.Join(dir, "derived", d2+".json")) {
		t.Errorf("d2 derived 不应删: %s", d2)
	}
	if !fileExists(filepath.Join(dir, "raw", d3+".jsonl.gz")) || !fileExists(filepath.Join(dir, "derived", d3+".json")) {
		t.Errorf("最新一天应保留: %s", d3)
	}
	// DB 同步：d1 清空；d2 仅删 raw artifact，derived 与 report 主记录保留；d3 全保留。
	if artifactCount(t, ctx, st, d1, "raw") != 0 || artifactCount(t, ctx, st, d1, "derived") != 0 || hasReport(t, ctx, st, "r-"+d1) {
		t.Errorf("d1 DB 行应同步清空")
	}
	if artifactCount(t, ctx, st, d2, "raw") != 0 || artifactCount(t, ctx, st, d2, "derived") != 1 || !hasReport(t, ctx, st, "r-"+d2) {
		t.Errorf("d2 仅 raw artifact 应删除，derived 与 report 主记录保留")
	}
	if artifactCount(t, ctx, st, d3, "raw") != 1 || artifactCount(t, ctx, st, d3, "derived") != 1 || !hasReport(t, ctx, st, "r-"+d3) {
		t.Errorf("d3 DB 行应保留")
	}
	// disabled 的保留期落 0，总量上限落实际值。
	pol, err := st.GetRetentionPolicy(ctx, "report")
	if err != nil {
		t.Fatalf("GetRetentionPolicy(report): %v", err)
	}
	if pol.RawDays != 0 || pol.SummaryDays != 0 || pol.MaxBytes != 250 {
		t.Errorf("retention_policy 落库值不对: %+v", pol)
	}
}

// TestEnforceRetentionDisabledSkipsCleanup 覆盖 <=0（关闭）语义：全关闭时不删任何档，policy 记 0。
func TestEnforceRetentionDisabledSkipsCleanup(t *testing.T) {
	st, ctx := newTestServiceStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	svc := NewService(st, Config{Dir: dir, RawRetention: -1, SumRetention: -1, MaxBytes: -1, Now: func() time.Time { return now }})
	oldDay := now.AddDate(0, 0, -400).Format("20060102")
	seedReportDay(t, ctx, st, dir, oldDay, 10, 10)

	if err := svc.EnforceRetention(ctx); err != nil {
		t.Fatalf("EnforceRetention: %v", err)
	}
	if !fileExists(filepath.Join(dir, "raw", oldDay+".jsonl.gz")) || !fileExists(filepath.Join(dir, "derived", oldDay+".json")) {
		t.Errorf("关闭留存时旧档不应删除: %s", oldDay)
	}
	if artifactCount(t, ctx, st, oldDay, "raw") != 1 || artifactCount(t, ctx, st, oldDay, "derived") != 1 || !hasReport(t, ctx, st, "r-"+oldDay) {
		t.Errorf("关闭留存时旧 DB 行不应删除: %s", oldDay)
	}
	pol, err := st.GetRetentionPolicy(ctx, "report")
	if err != nil {
		t.Fatalf("GetRetentionPolicy(report): %v", err)
	}
	if pol.RawDays != 0 || pol.SummaryDays != 0 || pol.MaxBytes != 0 {
		t.Errorf("关闭项应落 0: %+v", pol)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func testRound(id, startedAt string) Round {
	return Round{
		ID: id, StartedAt: startedAt, ElapsedMS: 25, OK: false,
		Items: []Item{
			{Target: "central", Kind: "alive", Result: "ok", ElapsedMS: 3, Detail: "ok", Raw: "HTTP 200"},
			{Target: "tmdb", Kind: "deep", Result: "timeout", ElapsedMS: 4000, Detail: "超时", Raw: "dial timeout raw"},
			{Target: "quark", Kind: "function", Result: "no_signal", ElapsedMS: 0, Detail: "未绑定凭据"},
		},
	}
}

func TestReadDayFilterAndValidation(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(nil, Config{Dir: dir})
	now := time.Now().UTC()
	day := now.Format("20060102")
	if err := svc.AppendRound(context.Background(), testRound("r-1", now.Format(time.RFC3339Nano))); err != nil {
		t.Fatal(err)
	}
	all, err := svc.ReadDay(day, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("lines=%d want 3", len(all))
	}
	if all[1].Raw != "dial timeout raw" || all[1].ElapsedMS != 4000 || all[1].Detail != "超时" {
		t.Errorf("raw line lost detail: %+v", all[1])
	}
	only, err := svc.ReadDay(day, "tmdb")
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0].Target != "tmdb" {
		t.Errorf("service filter=%+v", only)
	}
	if _, err := svc.ReadDay("../etc", ""); err == nil {
		t.Errorf("invalid day should error")
	}
	if _, err := svc.ReadDay("20260230", ""); err == nil {
		t.Errorf("invalid calendar day should error")
	}
	if _, err := svc.ReadDay("20000101", ""); !os.IsNotExist(err) {
		t.Errorf("missing day err=%v want os.ErrNotExist", err)
	}
}

func TestExportJSONMarkdownAndServiceFilter(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(nil, Config{Dir: dir})
	now := time.Now().UTC()
	day := now.Format("20060102")
	if err := svc.AppendRound(context.Background(), testRound("r-1", now.Format(time.RFC3339Nano))); err != nil {
		t.Fatal(err)
	}
	jb, err := svc.Export(day, day, "json", "")
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		From    string `json:"from"`
		To      string `json:"to"`
		Service string `json:"service"`
		Days    []struct {
			Day          string         `json:"day"`
			Total        int            `json:"total"`
			Rounds       int            `json:"rounds"`
			Failed       int            `json:"failed"`
			NoSignal     int            `json:"no_signal"`
			AvgElapsedMS int64          `json:"avg_elapsed_ms"`
			MaxElapsedMS int64          `json:"max_elapsed_ms"`
			ByTarget     map[string]int `json:"by_target"`
		} `json:"days"`
	}
	if err := json.Unmarshal(jb, &parsed); err != nil {
		t.Fatalf("json export invalid: %v\n%s", err, jb)
	}
	if len(parsed.Days) != 1 {
		t.Fatalf("days=%+v", parsed.Days)
	}
	d := parsed.Days[0]
	if d.Total != 3 || d.Rounds != 1 || d.Failed != 2 || d.NoSignal != 1 || d.MaxElapsedMS != 4000 {
		t.Errorf("agg=%+v", d)
	}
	if d.ByTarget["tmdb"] != 1 || d.ByTarget["central"] != 1 {
		t.Errorf("by_target=%v", d.ByTarget)
	}

	fb, err := svc.Export(day, day, "json", "tmdb")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fb), "tmdb") || strings.Contains(string(fb), `"central"`) {
		t.Errorf("service filter export=%s", fb)
	}
	var filtered struct {
		Service string `json:"service"`
		Days    []struct {
			Total int `json:"total"`
		} `json:"days"`
	}
	if err := json.Unmarshal(fb, &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.Service != "tmdb" || len(filtered.Days) != 1 || filtered.Days[0].Total != 1 {
		t.Errorf("filtered=%+v", filtered)
	}

	mb, err := svc.Export(day, day, "md", "tmdb")
	if err != nil {
		t.Fatal(err)
	}
	md := string(mb)
	if !strings.Contains(md, "# 健康摘要") || !strings.Contains(md, "| 日期 |") || !strings.Contains(md, "tmdb=1") {
		t.Errorf("markdown=%s", md)
	}
	if strings.Contains(md, "central=1") {
		t.Errorf("markdown should filter out central: %s", md)
	}

	if _, err := svc.Export(day, day, "xml", ""); err == nil {
		t.Errorf("unsupported format should error")
	}
	if _, err := svc.Export(day, "19990101", "json", ""); err == nil {
		t.Errorf("from > to should error")
	}
	if _, err := svc.Export("bad", day, "json", ""); err == nil {
		t.Errorf("bad day should error")
	}
}

func TestExportProbeRecordConsistency(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, Config{Dir: dir})
	now := time.Now().UTC()
	day := now.Format("20060102")
	if err := svc.AppendRound(ctx, testRound("r-1", now.Format(time.RFC3339Nano))); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertProbeRecordAt(ctx, store.ProbeRecord{RoundID: "r-1", Target: "tmdb", Kind: "deep", Result: "timeout"}, now); err != nil {
		t.Fatal(err)
	}
	jb, err := svc.Export(day, day, "json", "")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Days []struct {
			ProbeRecords *int `json:"probe_records"`
		} `json:"days"`
	}
	if err := json.Unmarshal(jb, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Days) != 1 || out.Days[0].ProbeRecords == nil || *out.Days[0].ProbeRecords != 1 {
		t.Errorf("probe_records consistency missing: %s", jb)
	}
	// 按服务过滤时不附全量 probe_records（口径不一致，避免误导）。
	fb, _ := svc.Export(day, day, "json", "tmdb")
	if strings.Contains(string(fb), "probe_records") {
		t.Errorf("filtered export should not include global probe_records: %s", fb)
	}
}
