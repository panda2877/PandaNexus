// Package report 实现 BR-11 报告、留存与配置快照：
// 原始层（raw，含探测值/耗时/错误原文）与派生成（derived 摘要）分离；按天分档 gzip；
// 保留期 raw 7 天 + 摘要 90 天 + 总量上限；按日/按服务回看；JSON + Markdown 导出；
// 配置快照脱敏（凭据不进快照）与差异对比。
package report

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"pandanexus/internal/store"
)

// Config 是报告服务参数。
type Config struct {
	Dir          string
	RawRetention time.Duration // 默认 7 天
	SumRetention time.Duration // 默认 90 天
	MaxBytes     int64         // 默认 200MB
	Now          func() time.Time
}

// Service 是报告服务。
type Service struct {
	st  *store.Store
	cfg Config
}

// NewService 构造报告服务。
func NewService(st *store.Store, cfg Config) *Service {
	if cfg.RawRetention <= 0 {
		cfg.RawRetention = 7 * 24 * time.Hour
	}
	if cfg.SumRetention <= 0 {
		cfg.SumRetention = 90 * 24 * time.Hour
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 200 << 20
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{st: st, cfg: cfg}
}

// Item 是报告中的一项（探测 / 告警 / 不变量）。
type Item struct {
	Target    string `json:"target"`
	Kind      string `json:"kind"`
	Result    string `json:"result"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Detail    string `json:"detail,omitempty"`
	Raw       string `json:"raw,omitempty"`
}

// Round 是一轮巡检的报告。
// Summary 可选：调用方追加的结构化摘要字段（如 BR-5 比例证据的 ratio / attribution），
// 会合并进 derived 摘要与 report 表 summary_json（核心字段 round_id/started_at/elapsed_ms/ok/items/failed 不被覆盖）。
type Round struct {
	ID        string         `json:"id"`
	StartedAt string         `json:"started_at"`
	ElapsedMS int64          `json:"elapsed_ms"`
	OK        bool           `json:"ok"`
	Items     []Item         `json:"items"`
	Summary   map[string]any `json:"summary,omitempty"`
}

// RawLine 是 raw 层的一行（按天分档 jsonl.gz）。
// 导出给 API/CLI 回看使用（字段语义不绑定具体存储格式，BR-R6）。
type RawLine struct {
	RoundID   string `json:"round_id"`
	TS        string `json:"ts"`
	Target    string `json:"target"`
	Kind      string `json:"kind"`
	Result    string `json:"result"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Detail    string `json:"detail,omitempty"`
	Raw       string `json:"raw,omitempty"`
}

// AppendRound 记录一轮巡检：raw 层写 jsonl.gz，derived 层写摘要，report 表落主记录。
func (s *Service) AppendRound(ctx context.Context, r Round) error {
	if r.StartedAt == "" {
		r.StartedAt = s.cfg.Now().UTC().Format(time.RFC3339)
	}
	if r.ID == "" {
		r.ID = "r-" + slug(r.StartedAt)
	}
	day := dayOf(r.StartedAt)

	rawPath := filepath.Join(s.cfg.Dir, "raw", day+".jsonl.gz")
	if err := appendGzipJSONL(rawPath, linesOf(r)); err != nil {
		return err
	}
	sumPath := filepath.Join(s.cfg.Dir, "derived", day+".json")
	summary := map[string]any{
		"round_id": r.ID, "started_at": r.StartedAt, "elapsed_ms": r.ElapsedMS, "ok": r.OK,
		"items": len(r.Items), "failed": countNotOK(r.Items),
	}
	// 摘要带前 8 条明细（已脱敏），供报告页直接看探针/续期结论。
	for i, it := range r.Items {
		if i >= 8 {
			break
		}
		if _, exists := summary["details"]; !exists {
			summary["details"] = []string{}
		}
		d := fmt.Sprintf("%s %s %s", it.Target, it.Result, it.Detail)
		summary["details"] = append(summary["details"].([]string), strings.TrimSpace(d))
	}
	if len(r.Summary) > 0 {
		// 结构化摘要字段（比例统计 / 归因）合并进 derived 摘要与 report 表。
		// 核心字段由服务统一生成，调用方不得覆盖。
		for k, v := range r.Summary {
			switch k {
			case "round_id", "started_at", "elapsed_ms", "ok", "items", "failed":
				continue
			}
			summary[k] = v
		}
	}
	if err := writeJSON(sumPath, summary); err != nil {
		return err
	}
	if s.st != nil {
		b, _ := json.Marshal(summary)
		if err := s.st.InsertReport(ctx, store.Report{
			ID: r.ID, StartedAt: r.StartedAt, ElapsedMS: r.ElapsedMS, OK: r.OK,
			SummaryJSON: string(b),
		}); err != nil {
			return err
		}
		if err := s.st.InsertReportArtifact(ctx, r.ID, day, "raw", rawPath, fileSize(rawPath)); err != nil {
			return err
		}
		if err := s.st.InsertReportArtifact(ctx, r.ID, day, "derived", sumPath, fileSize(sumPath)); err != nil {
			return err
		}
	}
	return s.EnforceRetention(ctx)
}

func linesOf(r Round) []RawLine {
	out := make([]RawLine, 0, len(r.Items))
	for _, it := range r.Items {
		out = append(out, RawLine{
			RoundID: r.ID, TS: r.StartedAt, Target: it.Target, Kind: it.Kind,
			Result: it.Result, ElapsedMS: it.ElapsedMS, Detail: it.Detail, Raw: it.Raw,
		})
	}
	if len(out) == 0 {
		out = append(out, RawLine{RoundID: r.ID, TS: r.StartedAt, Target: "round", Kind: "summary", Result: "ok"})
	}
	return out
}

func countNotOK(items []Item) int {
	n := 0
	for _, it := range items {
		if it.Result != "ok" {
			n++
		}
	}
	return n
}

// ReadDay 按日回看原始记录（BR-11.2），可按服务（探测目标名）过滤。
func (s *Service) ReadDay(day, service string) ([]RawLine, error) {
	if !validDay(day) {
		return nil, fmt.Errorf("report: 非法日期 %q（应为 YYYYMMDD）", day)
	}
	service = strings.TrimSpace(service)
	p := filepath.Join(s.cfg.Dir, "raw", day+".jsonl.gz")
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	var out []RawLine
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rl RawLine
		if err := json.Unmarshal([]byte(line), &rl); err != nil {
			continue
		}
		if service != "" && rl.Target != service {
			continue
		}
		out = append(out, rl)
	}
	return out, sc.Err()
}

// Export 导出指定时间段的健康摘要（BR-11.3），支持 json 与 md 两种形式；
// service 非空时只统计该服务（探测目标名）的记录。导出结构面向语义而非存储细节（BR-R6）：
// 只含日期、探测计数、轮次数、失败/无信号、耗时统计与各服务计数；
// 当服务实例带库时额外附 probe_records（该日 probe_record 条数）供核对落库一致性。
func (s *Service) Export(fromDay, toDay, format, service string) ([]byte, error) {
	if !validDay(fromDay) || !validDay(toDay) {
		return nil, fmt.Errorf("report: 非法日期范围 %q ~ %q（应为 YYYYMMDD）", fromDay, toDay)
	}
	if fromDay > toDay {
		return nil, fmt.Errorf("report: 起始日 %s 晚于截止日 %s", fromDay, toDay)
	}
	service = strings.TrimSpace(service)
	type dayAgg struct {
		Day          string         `json:"day"`
		Total        int            `json:"total"`
		Rounds       int            `json:"rounds"`
		Failed       int            `json:"failed"`
		NoSignal     int            `json:"no_signal"`
		AvgElapsedMS int64          `json:"avg_elapsed_ms"`
		MaxElapsedMS int64          `json:"max_elapsed_ms"`
		ByTarget     map[string]int `json:"by_target"`
		ProbeRecords *int           `json:"probe_records,omitempty"`
	}
	// probe_record 一致性核对：仅全量导出（未按服务过滤）时附上按日条数，
	// 因为 probe_record 的 target 口径与 report raw 的 target 可能不完全一致（如媒体链路探测）。
	var probeByDay map[string]int
	if service == "" && s.st != nil {
		if m, err := s.st.CountProbeRecordsByDay(context.Background(), fromDay, toDay); err == nil {
			probeByDay = m
		}
	}
	days, err := s.rawDays()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var aggs []dayAgg
	for _, d := range days {
		if d < fromDay || d > toDay {
			continue
		}
		lines, err := s.ReadDay(d, service)
		if err != nil {
			continue
		}
		roundSet := map[string]struct{}{}
		a := dayAgg{Day: d, Total: len(lines), ByTarget: map[string]int{}}
		var elapsedSum int64
		for _, l := range lines {
			a.ByTarget[l.Target]++
			if l.RoundID != "" {
				roundSet[l.RoundID] = struct{}{}
			}
			if l.Result != "ok" {
				a.Failed++
			}
			if l.Result == "no_signal" {
				a.NoSignal++
			}
			elapsedSum += l.ElapsedMS
			if l.ElapsedMS > a.MaxElapsedMS {
				a.MaxElapsedMS = l.ElapsedMS
			}
		}
		a.Rounds = len(roundSet)
		if a.Total > 0 {
			a.AvgElapsedMS = elapsedSum / int64(a.Total)
		}
		if probeByDay != nil {
			if n, ok := probeByDay[d]; ok {
				nn := n
				a.ProbeRecords = &nn
			}
		}
		aggs = append(aggs, a)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "json":
		b, err := json.MarshalIndent(map[string]any{
			"from": fromDay, "to": toDay, "service": service,
			"days": aggs, "generated_at": s.cfg.Now().UTC().Format(time.RFC3339),
		}, "", "  ")
		return append(b, '\n'), err
	case "md", "markdown":
		var b strings.Builder
		title := fmt.Sprintf("# 健康摘要 %s ~ %s\n\n", fromDay, toDay)
		if service != "" {
			title = fmt.Sprintf("# 健康摘要 %s ~ %s（服务 %s）\n\n", fromDay, toDay, service)
		}
		b.WriteString(title)
		b.WriteString("| 日期 | 探测数 | 轮次数 | 失败数 | 无信号 | 平均耗时ms | 最大耗时ms | 各服务计数 |\n|---|---|---|---|---|---|---|---|\n")
		for _, a := range aggs {
			var parts []string
			keys := make([]string, 0, len(a.ByTarget))
			for k := range a.ByTarget {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%d", k, a.ByTarget[k]))
			}
			b.WriteString(fmt.Sprintf("| %s | %d | %d | %d | %d | %d | %d | %s |\n",
				a.Day, a.Total, a.Rounds, a.Failed, a.NoSignal, a.AvgElapsedMS, a.MaxElapsedMS, strings.Join(parts, " ")))
		}
		return []byte(b.String()), nil
	default:
		return nil, fmt.Errorf("report: 不支持的导出格式 %q", format)
	}
}

// validDay 校验日档格式 YYYYMMDD（同时防止 ReadDay 拼出越界路径）。
func validDay(d string) bool {
	if len(d) != 8 {
		return false
	}
	_, err := time.Parse("20060102", d)
	return err == nil
}

// ---------- 配置快照（BR-11.4） ----------

// Snapshot 是脱敏后的配置快照（凭据一律不进快照，BR-R5）。
type Snapshot struct {
	Central      map[string]any `json:"central"`
	EmbySwitches map[string]any `json:"emby_switches"`
	Exposures    []string       `json:"exposures"`
	Classify     []string       `json:"classify_rules"`
	ProxySummary string         `json:"proxy_subscription_summary"`
}

// Redact 摘掉 credentials：任何键名包含 cookie/password/secret/token/apikey/webhook 的值替换为 ***。
func Redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "cookie") || strings.Contains(lk, "password") ||
				strings.Contains(lk, "secret") || strings.Contains(lk, "token") ||
				strings.Contains(lk, "apikey") || strings.Contains(lk, "api_key") ||
				strings.Contains(lk, "webhook") {
				out[k] = "***"
				continue
			}
			out[k] = Redact(val)
		}
		return out
	case map[string]string:
		out := map[string]any{}
		for k, val := range x {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "cookie") || strings.Contains(lk, "password") ||
				strings.Contains(lk, "secret") || strings.Contains(lk, "token") ||
				strings.Contains(lk, "apikey") || strings.Contains(lk, "api_key") {
				out[k] = "***"
				continue
			}
			out[k] = val
		}
		return out
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			out = append(out, Redact(e))
		}
		return out
	default:
		return v
	}
}

// SaveSnapshot 计算 SHA、落 config_snapshot，返回 id 与 sha。
func (s *Service) SaveSnapshot(ctx context.Context, snap Snapshot) (int64, string, error) {
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(b)
	sha := hex.EncodeToString(sum[:])
	id, err := s.st.InsertConfigSnapshot(ctx, sha, string(b))
	return id, sha, err
}

// DiffSnapshots 对比两份快照（BR-11.4：改动前后比对），返回差异文本列表。
func DiffSnapshots(a, b string) ([]string, error) {
	var ma, mb map[string]any
	if err := json.Unmarshal([]byte(a), &ma); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(b), &mb); err != nil {
		return nil, err
	}
	var out []string
	diffMaps("", ma, mb, &out)
	sort.Strings(out)
	return out, nil
}

func diffMaps(prefix string, a, b map[string]any, out *[]string) {
	seen := map[string]bool{}
	for k, va := range a {
		seen[k] = true
		path := prefix + k
		vb, ok := b[k]
		if !ok {
			*out = append(*out, fmt.Sprintf("- %s: %v", path, va))
			continue
		}
		ma, oka := va.(map[string]any)
		mb, okb := vb.(map[string]any)
		if oka && okb {
			diffMaps(path+".", ma, mb, out)
			continue
		}
		ja, _ := json.Marshal(va)
		jb, _ := json.Marshal(vb)
		if string(ja) != string(jb) {
			*out = append(*out, fmt.Sprintf("~ %s: %v → %v", path, va, vb))
		}
	}
	for k, vb := range b {
		if !seen[k] {
			*out = append(*out, fmt.Sprintf("+ %s: %v", prefix+k, vb))
		}
	}
}

// ---------- 留存与上限 ----------

// EnforceRetention 清理超期 raw/摘要，并执行总量上限（删最旧）。
func (s *Service) EnforceRetention(_ context.Context) error {
	now := s.cfg.Now()
	// raw 保留期
	if days, err := listDirDays(filepath.Join(s.cfg.Dir, "raw")); err == nil {
		for _, d := range days {
			if t, err := time.Parse("20060102", d); err == nil && now.Sub(t) > s.cfg.RawRetention {
				_ = os.Remove(filepath.Join(s.cfg.Dir, "raw", d+".jsonl.gz"))
			}
		}
	}
	// 摘要保留期
	if days, err := listDirDays(filepath.Join(s.cfg.Dir, "derived")); err == nil {
		for _, d := range days {
			if t, err := time.Parse("20060102", d); err == nil && now.Sub(t) > s.cfg.SumRetention {
				_ = os.Remove(filepath.Join(s.cfg.Dir, "derived", d+".json"))
			}
		}
	}
	// 总量上限：从最旧一天开始删，直到低于上限
	for {
		total := dirSize(s.cfg.Dir)
		if total <= s.cfg.MaxBytes {
			break
		}
		oldest := oldestFile(s.cfg.Dir)
		if oldest == "" {
			break
		}
		_ = os.Remove(oldest)
	}
	return nil
}

// ---------- 工具 ----------

func appendGzipJSONL(path string, lines []RawLine) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			gz.Close()
			return err
		}
		if _, err := gz.Write(append(b, '\n')); err != nil {
			gz.Close()
			return err
		}
	}
	return gz.Close()
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func dayOf(ts string) string {
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02"} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC().Format("20060102")
		}
	}
	return time.Now().UTC().Format("20060102")
}

func slug(s string) string {
	r := strings.NewReplacer(":", "", "-", "", "T", "", "Z", "", "+", "")
	return r.Replace(s)
}

func fileSize(p string) int64 {
	if fi, err := os.Stat(p); err == nil {
		return fi.Size()
	}
	return 0
}

func listDirDays(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if i := strings.IndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func (s *Service) rawDays() ([]string, error) {
	return listDirDays(filepath.Join(s.cfg.Dir, "raw"))
}

func dirSize(dir string) int64 {
	var total int64
	filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func oldestFile(dir string) string {
	var files []string
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if len(files) == 0 {
		return ""
	}
	sort.Strings(files)
	return files[0]
}

// CopyN 便于测试读取。
var _ = io.Discard
