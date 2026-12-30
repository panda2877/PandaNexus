package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"pandanexus/internal/store"
)

// BR-12 迁移快照与回滚预案。
//
// 快照结构复用 BR-11 的 Snapshot / Redact / SaveSnapshot / DiffSnapshots，
// 但不改变它们既有签名与语义：本文件只提供「把迁移输入映射进 Snapshot」的构建器
// 以及离线可断言的回滚预案生成器。

// MigrationSnapshotInput 是迁移现状快照的输入（BR-12.7 范围）：
// 媒体库/观看/收藏/用户由 EmbyData 摘要覆盖，分类规则由 Rules，
// 代理配置由 ProxySummary（只接受摘要文本），文件共享设置由 Share。
type MigrationSnapshotInput struct {
	Hostname     string
	Config       map[string]any
	Rules        []any
	Exposures    []string
	EmbySwitches map[string]any
	ProxySummary string
	EmbyData     map[string]any
	Share        map[string]any
	Notes        []string
}

// sensitiveAssignmentRe 匹配文本中形如 cookie=xxx / "password": "xxx" 的凭据赋值。
var sensitiveAssignmentRe = regexp.MustCompile(`(?i)(cookie|password|secret|token|apikey|api_key|webhook)(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)

// scrubText 把文本里可能内嵌的凭据赋值替换为 ***。
func scrubText(s string) string {
	if s == "" {
		return s
	}
	return sensitiveAssignmentRe.ReplaceAllString(s, "${1}${2}***")
}

// canonicalRedact 把任意 Go 值经 JSON 规范化（保证 map 递归与数字形态稳定）后交给 Redact，
// 再对字符串值做文本级凭据擦除。整份快照输出都经过这里。
func canonicalRedact(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return scrubRedacted(Redact(v))
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var norm any
	if err := dec.Decode(&norm); err != nil {
		return scrubRedacted(Redact(v))
	}
	return scrubRedacted(Redact(norm))
}

func scrubRedacted(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = scrubRedacted(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = scrubRedacted(e)
		}
		return out
	case string:
		return scrubText(x)
	default:
		return v
	}
}

// sanitizeProxySummary 只保留「节点数/策略组数/规则数」这类脱敏摘要文本，
// 订阅原文（含代理 URI、YAML 列表、超长 base64 订阅块）一律丢弃。
func sanitizeProxySummary(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var kept []string
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "://") ||
			strings.Contains(lower, "proxies:") ||
			strings.Contains(lower, "proxy-groups:") ||
			strings.Contains(lower, "payload:") ||
			strings.Contains(lower, "vmess") ||
			strings.Contains(lower, "vless") ||
			strings.Contains(lower, "trojan") ||
			strings.Contains(lower, "shadowsocks") ||
			strings.Contains(lower, "ssr") ||
			strings.HasPrefix(line, "- ") ||
			strings.HasPrefix(line, "{") ||
			strings.HasPrefix(line, "[") {
			continue
		}
		// 超长单行通常是订阅 base64 块，不视为摘要。
		if len(line) > 200 {
			continue
		}
		// 摘要行需含摘要关键字或数字（如「节点数=12 策略组数=3 规则数=25」）。
		if !strings.Contains(lower, "节点") && !strings.Contains(lower, "策略组") &&
			!strings.Contains(lower, "规则") && !strings.Contains(lower, "node") &&
			!strings.Contains(lower, "group") && !strings.Contains(lower, "rule") &&
			!strings.ContainsAny(line, "0123456789") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return ""
	}
	return scrubText(strings.Join(kept, "；"))
}

// BuildMigrationSnapshot 把迁移输入映射进 BR-11 的 Snapshot，并保证整份输出脱敏：
//   - Central: hostname / config / emby_data / share / notes
//   - Classify: 分类规则（非字符串规则按稳定 JSON 序列化）
//   - Exposures / EmbySwitches / ProxySummary
func BuildMigrationSnapshot(in MigrationSnapshotInput) Snapshot {
	exposures := make([]string, 0, len(in.Exposures))
	for _, e := range in.Exposures {
		exposures = append(exposures, scrubText(e))
	}
	classify := make([]string, 0, len(in.Rules))
	for _, r := range in.Rules {
		if s, ok := r.(string); ok {
			classify = append(classify, scrubText(s))
			continue
		}
		b, err := json.Marshal(r)
		if err != nil {
			classify = append(classify, scrubText(fmt.Sprint(r)))
			continue
		}
		classify = append(classify, scrubText(string(b)))
	}
	notes := make([]string, 0, len(in.Notes))
	for _, n := range in.Notes {
		notes = append(notes, scrubText(n))
	}

	central := map[string]any{
		"hostname":  scrubText(in.Hostname),
		"config":    canonicalRedact(in.Config),
		"emby_data": canonicalRedact(in.EmbyData),
		"share":     canonicalRedact(in.Share),
		"notes":     notes,
	}
	embySwitches := map[string]any{}
	if in.EmbySwitches != nil {
		if v, ok := canonicalRedact(in.EmbySwitches).(map[string]any); ok {
			embySwitches = v
		}
	}
	if v, ok := canonicalRedact(central).(map[string]any); ok {
		central = v
	}

	return Snapshot{
		Central:      central,
		EmbySwitches: embySwitches,
		Exposures:    exposures,
		Classify:     classify,
		ProxySummary: sanitizeProxySummary(in.ProxySummary),
	}
}

// MigrationSnapshotFromStore 从 config_snapshot 表读回一份迁移快照。
func MigrationSnapshotFromStore(ctx context.Context, st *store.Store, id int64) (Snapshot, error) {
	if st == nil {
		return Snapshot{}, errors.New("report: store 为空")
	}
	cs, err := st.GetConfigSnapshot(ctx, id)
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal([]byte(cs.ContentJSON), &snap); err != nil {
		return Snapshot{}, fmt.Errorf("report: 解析快照 %d 失败: %w", id, err)
	}
	return snap, nil
}

// RollbackStep 是回滚预案中的一步。
// ReadOnlyOnOldEnv 表示该步骤对旧环境不做任何写操作（旧环境全程只读，BR-12.6）。
type RollbackStep struct {
	Order            int    `json:"order"`
	Title            string `json:"title"`
	Detail           string `json:"detail"`
	ReadOnlyOnOldEnv bool   `json:"read_only_on_old_env"`
}

// MarkdownLine 输出一行可读 Markdown。
func (s RollbackStep) MarkdownLine() string {
	tag := "旧环境只读"
	if !s.ReadOnlyOnOldEnv {
		tag = "涉及写操作"
	}
	return fmt.Sprintf("%d. **%s**（%s）：%s", s.Order, s.Title, tag, s.Detail)
}

// RollbackPlanMarkdown 把回滚预案渲染成 Markdown 文本。
func RollbackPlanMarkdown(steps []RollbackStep) string {
	var b strings.Builder
	b.WriteString("# BR-12 回滚预案\n\n")
	for _, s := range steps {
		b.WriteString(s.MarkdownLine())
		b.WriteString("\n")
	}
	return b.String()
}

// BuildRollbackPlan 生成回滚预案（BR-12.4 / BR-12.6）：
// 停新宿主服务 → 基线快照还原新宿主 config → frp/入口切回旧环境 →
// 只读校验旧环境 /healthz 与 /api/v1/health 及快照 SHA → 旧环境零写操作。
// 先用 DiffSnapshots(baseline, current) 把差异逐条列进步骤。
func BuildRollbackPlan(baselineSnapshotID int64, baselineSHA string, current, baseline Snapshot, opts map[string]string) []RollbackStep {
	opt := func(k, def string) string {
		if v := strings.TrimSpace(opts[k]); v != "" {
			return v
		}
		return def
	}
	oldHost := opt("old_host", "旧环境")
	frpEntry := opt("frp_entry", "frp 入口（旧环境）")
	configPath := opt("config_path", "/opt/pandanexus/config.yaml")
	newHost := opt("new_host", "新宿主")
	oldBase := opt("old_health_url", "http://"+oldHost)

	// 差异逐条列出（基线 vs 当前）。
	var diffLines []string
	bCur, errCur := json.Marshal(current)
	bBase, errBase := json.Marshal(baseline)
	if errCur == nil && errBase == nil {
		if diffs, err := DiffSnapshots(string(bBase), string(bCur)); err == nil {
			diffLines = diffs
		}
	}
	diffDetail := "基线快照与当前快照无差异。"
	if len(diffLines) > 0 {
		diffDetail = "以下差异需逐项回退：\n" + strings.Join(diffLines, "\n")
	}

	steps := []RollbackStep{
		{
			Order:            1,
			Title:            "停止新宿主服务",
			Detail:           fmt.Sprintf("在 %s 停止新宿主服务：systemctl stop pandanexus pandanexus-gateway emby（或对应编排单元），确认进程退出。旧环境只读：不登录旧环境执行任何写操作。", newHost),
			ReadOnlyOnOldEnv: true,
		},
		{
			Order: 2,
			Title: "用基线快照还原新宿主配置",
			Detail: fmt.Sprintf("使用基线快照 #%d（SHA %s）还原新宿主 %s 的关键键：central、emby_switches、exposures、classify_rules、proxy_subscription_summary。写回后校验配置内容与基线快照一致；旧环境不做任何写操作。",
				baselineSnapshotID, baselineSHA, configPath),
			ReadOnlyOnOldEnv: true,
		},
		{
			Order:            3,
			Title:            "核对快照差异",
			Detail:           fmt.Sprintf("DiffSnapshots(基线=%d, 当前)：%s", baselineSnapshotID, diffDetail),
			ReadOnlyOnOldEnv: true,
		},
		{
			Order:            4,
			Title:            "frp/入口切回旧环境",
			Detail:           fmt.Sprintf("将 %s 的 frp/入口网关切回 %s；仅切换入口路由指向，不修改旧环境内部配置，旧环境保持只读。", frpEntry, oldHost),
			ReadOnlyOnOldEnv: true,
		},
		{
			Order: 5,
			Title: "只读校验旧环境健康与快照 SHA",
			Detail: fmt.Sprintf("对旧环境 %s 执行只读校验：GET %s/healthz 与 GET %s/api/v1/health 均应返回 200；校验旧环境当前快照 SHA 对回基线 SHA %s（基线快照 #%d）。旧环境只读，禁止重启/改配置/删数据等任何写操作。",
				oldHost, oldBase, oldBase, baselineSHA, baselineSnapshotID),
			ReadOnlyOnOldEnv: true,
		},
		{
			Order:            6,
			Title:            "确认旧环境保持可运行且零写操作",
			Detail:           "确认旧环境在验收通过前保持可运行（BR-12.6），全程只读、不执行任何写操作；记录 rollback 运行结果与上述校验明细，归档回滚日志。",
			ReadOnlyOnOldEnv: true,
		},
	}

	// opts 中的其他键按 key 排序补充到第 6 步明细，保证输出确定。
	var extraKeys []string
	for k := range opts {
		switch k {
		case "old_host", "new_host", "frp_entry", "config_path", "old_health_url":
			continue
		}
		extraKeys = append(extraKeys, k)
	}
	if len(extraKeys) > 0 {
		sort.Strings(extraKeys)
		var parts []string
		for _, k := range extraKeys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, scrubText(opts[k])))
		}
		steps[len(steps)-1].Detail += " 附加参数：" + strings.Join(parts, "，") + "。"
	}
	return steps
}
