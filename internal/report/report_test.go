package report

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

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
