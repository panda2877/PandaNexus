// capacity.go BR-9 容量与配额展示层：GET /api/v1/capacity 与 /capacity 页面。
//
// 数据源是库里各 target 的最新一条 capacity_snapshot（由 internal/capacity 采集落库）。
// 无信号源（signal=no_signal）显式标注并展示 detail，不显示 0。
package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"pandanexus/internal/capacity"
	"pandanexus/internal/store"
)

// capacityTargets 是 BR-9 的四类目标及中文标签（固定展示顺序）。
var capacityTargets = []struct {
	Target string
	Label  string
}{
	{capacity.Target115, "115 配额"},
	{capacity.TargetQuark, "夸克配额"},
	{capacity.TargetDisk, "宿主磁盘"},
	{capacity.TargetIndex, "媒体库索引"},
}

func capacityLabel(target string) string {
	for _, t := range capacityTargets {
		if t.Target == target {
			return t.Label
		}
	}
	return target
}

// CapacityJSON 是容量项视图（/api/v1/capacity 与页面共用）。
type CapacityJSON struct {
	Target          string  `json:"target"`
	Label           string  `json:"label"`
	Total           int64   `json:"total"`
	Used            int64   `json:"used"`
	Free            int64   `json:"free"`
	UsedPercent     float64 `json:"used_percent"`
	TotalHuman      string  `json:"total_human"`
	UsedHuman       string  `json:"used_human"`
	FreeHuman       string  `json:"free_human"`
	Source          string  `json:"source"`
	Signal          string  `json:"signal"`
	NoSignal        bool    `json:"no_signal"`
	Detail          string  `json:"detail"`
	CapturedAt      string  `json:"captured_at"`
	CapturedAtLocal string  `json:"captured_at_local"`

	// 页面展示用（不进 JSON）。
	PercentText string `json:"-"`
	Missing     bool   `json:"-"`
}

// humanizeBytes 把字节数转人类可读（B / KiB / MiB / GiB / TiB）。
func humanizeBytes(n int64) string {
	if n < 0 {
		return "—"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// localTimeText 把 RFC3339 时间转成本地可读文本（解析失败时原样返回）。
func localTimeText(raw string) string {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.In(time.Local).Format("2006-01-02 15:04:05 MST")
	}
	return raw
}

// capacityItem 由一条快照构造展示项。
func capacityItem(c store.CapacitySnapshot) CapacityJSON {
	it := CapacityJSON{
		Target:          c.Target,
		Label:           capacityLabel(c.Target),
		Total:           c.Total,
		Used:            c.Used,
		Free:            c.Free,
		TotalHuman:      humanizeBytes(c.Total),
		UsedHuman:       humanizeBytes(c.Used),
		FreeHuman:       humanizeBytes(c.Free),
		Source:          c.Source,
		Signal:          c.Signal,
		NoSignal:        c.Signal == capacity.SignalNoSignal,
		Detail:          c.Detail,
		CapturedAt:      c.CapturedAt,
		CapturedAtLocal: localTimeText(c.CapturedAt),
		PercentText:     "—",
	}
	if !it.NoSignal && c.Total > 0 {
		it.UsedPercent = float64(c.Used) / float64(c.Total) * 100
		// 媒体库索引的 total 就是索引体积本身，百分比无意义。
		if c.Target != capacity.TargetIndex {
			it.PercentText = fmt.Sprintf("%.1f%%", it.UsedPercent)
		}
	}
	return it
}

// capacityViews 读取各目标最新快照并补齐四类目标（缺失的目标标记 Missing）。
// 返回 nil 表示库里暂无任何容量快照。
func (s *Server) capacityViews(ctx context.Context) []CapacityJSON {
	var snaps []store.CapacitySnapshot
	if s.st != nil {
		if cs, err := s.st.LatestCapacity(ctx); err == nil {
			snaps = cs
		}
	}
	if len(snaps) == 0 {
		return nil
	}
	byTarget := map[string]store.CapacitySnapshot{}
	for _, c := range snaps {
		byTarget[c.Target] = c
	}
	out := make([]CapacityJSON, 0, len(capacityTargets))
	for _, t := range capacityTargets {
		if c, ok := byTarget[t.Target]; ok {
			it := capacityItem(c)
			it.Label = t.Label
			out = append(out, it)
			continue
		}
		out = append(out, CapacityJSON{
			Target: t.Target, Label: t.Label, Missing: true,
			Signal: capacity.SignalNoSignal, NoSignal: true,
			Detail: "暂无该目标快照", CapturedAtLocal: "—", PercentText: "—",
		})
	}
	return out
}

func (s *Server) handleAPICapacity(w http.ResponseWriter, r *http.Request) {
	items := s.capacityViews(r.Context())
	if items == nil {
		items = []CapacityJSON{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":        items,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleCapacityPage(w http.ResponseWriter, r *http.Request) {
	items := s.capacityViews(r.Context())
	s.render(w, r, "capacity", "capacity", "容量与配额", map[string]any{
		"Items":  items,
		"HasAny": len(items) > 0,
	})
}

func init() {
	addPage("capacity", `<h1>容量与配额</h1>
<p class="sub">四类目标（115 配额 / 夸克配额 / 宿主磁盘 / 媒体库索引）的最新快照；无信号源显式标注，不显示 0。</p>
{{if .HasAny}}
{{range .Items}}
<div class="card">
  <h3 style="margin:0 0 8px;font-size:15px">{{.Label}} <span class="sub">{{.Target}}</span>{{if .NoSignal}} <span class="warn">无信号源</span>{{end}}</h3>
  {{if .Missing}}
  <p class="sub" style="margin:0">暂无该目标快照。</p>
  {{else if .NoSignal}}
  <p style="margin:0"><span class="warn">无信号源</span>{{if .Detail}}：{{.Detail}}{{else}}：未采集到可用读数{{end}}</p>
  {{else}}
  <table>
    <tr><th>总容量</th><th>已用</th><th>剩余</th><th>已用百分比</th></tr>
    <tr><td>{{.TotalHuman}}</td><td>{{.UsedHuman}}</td><td>{{.FreeHuman}}</td><td>{{.PercentText}}</td></tr>
  </table>
  {{if .Detail}}<p class="sub" style="margin:6px 0 0">{{.Detail}}</p>{{end}}
  {{end}}
  <p class="sub" style="margin:6px 0 0">来源：<code>{{if .Source}}{{.Source}}{{else}}—{{end}}</code> · 采集时间：{{if .CapturedAtLocal}}{{.CapturedAtLocal}}{{else}}—{{end}}{{if .CapturedAt}} <span>（{{.CapturedAt}}）</span>{{end}}</p>
</div>
{{end}}
{{else}}
<div class="card"><p class="sub" style="margin:0">暂无容量快照。</p></div>
{{end}}
<p class="sub">结构化数据：<a href="/api/v1/capacity">/api/v1/capacity</a></p>`)
}
