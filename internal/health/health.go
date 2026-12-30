// Package health 实现 BR-7 健康与告警：探测（存活/功能/深探测）、历史值、告警分级与去重、
// 通知适配器（webhook / agent 预留）、重试留痕、交叉验证、「无信号源」。
package health

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"pandanexus/internal/store"
)

// 级别（BR-7.6）。
const (
	LevelCritical = "critical"
	LevelWarning  = "warning"
	LevelInfo     = "info"
)

// 探测结果取值。
const (
	ResultOK       = "ok"
	ResultFailed   = "failed"
	ResultTimeout  = "timeout"
	ResultNoSignal = "no_signal" // BR-7.12
)

// 探测类型（BR-7 §3）。
const (
	KindAlive    = "alive"    // 存活 60s
	KindFunction = "function" // 功能可用 5min
	KindDeep     = "deep"     // 深探测 10min
)

// ProbeResult 是一次探测的结果。
type ProbeResult struct {
	Target    string
	Kind      string
	Result    string
	ElapsedMS int64
	Detail    string
	Raw       string
}

// Prober 探测函数：返回 ProbeResult（不返回 error，失败由 Result 表达）。
type Prober func(ctx context.Context) ProbeResult

// Notifier 通知通道适配器（BR-7 §1）。kind: webhook | agent（预留）| fake
type Notifier interface {
	Name() string
	Send(ctx context.Context, msg Message) error
}

// Message 是推送内容。
type Message struct {
	Level     string
	DedupeKey string
	Title     string
	Detail    string
}

// Manager 是健康与告警管理器。
type Manager struct {
	st        *store.Store
	probers   map[string]Prober
	notifiers []Notifier
	roundID   string
	now       func() time.Time
	maxRetry  int
}

// NewManager 构造管理器。
func NewManager(st *store.Store, notifiers []Notifier) *Manager {
	return &Manager{st: st, probers: map[string]Prober{}, notifiers: notifiers, now: time.Now, maxRetry: 3}
}

// Register 注册一个探测项。
func (m *Manager) Register(target, kind string, p Prober) { m.probers[target] = p; _ = kind }

// RoundID 设置本轮巡检标识（报告关联用）。
func (m *Manager) SetRoundID(id string) { m.roundID = id }

// Probe 执行所有注册的探测项，记录历史值，返回本轮结果。
func (m *Manager) Probe(ctx context.Context) []ProbeResult {
	out := make([]ProbeResult, 0, len(m.probers))
	round := m.roundID
	if round == "" {
		round = m.now().UTC().Format("20060102T150405")
	}
	for target, p := range m.probers {
		start := m.now()
		res := p(ctx)
		res.Target = target
		if res.Result == "" {
			res.Result = ResultNoSignal
		}
		if res.ElapsedMS == 0 {
			res.ElapsedMS = m.now().Sub(start).Milliseconds()
		}
		if m.st != nil {
			_ = m.st.InsertProbeRecord(ctx, store.ProbeRecord{
				RoundID: round, Target: res.Target, Kind: res.Kind, Result: res.Result,
				ElapsedMS: res.ElapsedMS, Detail: res.Detail, Raw: res.Raw,
			})
		}
		out = append(out, res)
	}
	return out
}

// ProbeOnce 只执行单个目标的探测（供 API 手动触发）。
func (m *Manager) ProbeOnce(ctx context.Context, target string) (ProbeResult, error) {
	p, ok := m.probers[target]
	if !ok {
		return ProbeResult{}, fmt.Errorf("health: 未注册探测项 %q", target)
	}
	res := p(ctx)
	res.Target = target
	return res, nil
}

// FirstFailureAndDuration 返回目标在 since 之后的首次失败时间与持续时长（BR-7.11）。
func (m *Manager) FirstFailureAndDuration(ctx context.Context, target string, since time.Time) (time.Time, time.Duration, error) {
	if m.st == nil {
		return time.Time{}, 0, nil
	}
	first, err := m.st.FirstFailureSince(ctx, target, since)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, 0, nil
		}
		return time.Time{}, 0, err
	}
	return first, m.now().Sub(first), nil
}

// ---------- 告警 ----------

// Alert 是一条告警。
type Alert struct {
	Level  string
	Key    string
	Title  string
	Detail string
}

// Alerter 是告警上报/恢复的最小接口（*Manager 实现）。
// 服务层通过它注入告警能力，避免直接依赖 *Manager 或 server；nil 时调用方自行忽略。
type Alerter interface {
	Raise(ctx context.Context, a Alert) (bool, error)
	Resolve(ctx context.Context, dedupeKey, title, detail string) (bool, error)
}

// 静默故障（BR-7.5）告警去重键。
const (
	// AlertKeyRateLimit115：115（或其它网盘账号）触发风控限流。
	AlertKeyRateLimit115 = "netdisk:115_rate_limited"
	// AlertKeyCrossPanFailed：跨盘复制连续失败超阈值。
	AlertKeyCrossPanFailed = "transfer:crosspan_failed"
	// AlertKeyOrganizeStuck：资源卡在待整理目录超过阈值。
	AlertKeyOrganizeStuck = "organize:inbox_stuck"
)

// Raise 上报一条告警：按 dedupe key 去重（BR-7.8），去重期间不重复推送。
// 返回是否实际触发了推送。
func (m *Manager) Raise(ctx context.Context, a Alert) (bool, error) {
	if a.Level == "" {
		a.Level = LevelWarning
	}
	if m.st != nil {
		cur, err := m.st.GetAlertState(ctx, a.Key)
		if err == nil && cur.State == "open" {
			return false, nil // 同一故障 open 期间不重复推（BR-7.8）
		}
		now := m.now().UTC().Format(time.RFC3339)
		st := store.AlertState{
			DedupeKey: a.Key, Level: a.Level, State: "open", Title: a.Title, Detail: a.Detail,
			FirstSeenAt: now, UpdatedAt: now,
		}
		if err == nil && cur.FirstSeenAt != "" {
			st.FirstSeenAt = cur.FirstSeenAt
		}
		if err := m.st.UpsertAlertState(ctx, st); err != nil {
			return false, err
		}
	}
	return m.notify(ctx, Message{Level: a.Level, DedupeKey: a.Key, Title: a.Title, Detail: a.Detail})
}

// Broadcast 把一条消息推给所有已配置通道，返回成功投递的通道数（BR-7 §1）。
// 用于「测试消息」与不需要去重/落库的自定义推送。
func (m *Manager) Broadcast(ctx context.Context, msg Message) (int, error) {
	ok := 0
	var lastErr error
	for _, n := range m.notifiers {
		if err := n.Send(ctx, msg); err != nil {
			lastErr = err
			continue
		}
		ok++
	}
	if ok == 0 && lastErr != nil {
		return 0, lastErr
	}
	return ok, nil
}

// Notifiers 返回已配置的通道名（界面展示用）。
func (m *Manager) Notifiers() []string {
	out := make([]string, 0, len(m.notifiers))
	for _, n := range m.notifiers {
		out = append(out, n.Name())
	}
	return out
}

// Resolve 标记告警恢复：critical 与 warning 恢复时也通知（BR-7.7）。
func (m *Manager) Resolve(ctx context.Context, dedupeKey, title, detail string) (bool, error) {
	if m.st == nil {
		return false, nil
	}
	cur, err := m.st.GetAlertState(ctx, dedupeKey)
	if err != nil {
		return false, nil
	}
	if cur.State != "open" {
		return false, nil
	}
	now := m.now().UTC().Format(time.RFC3339)
	cur.State = "resolved"
	cur.ResolvedAt = now
	cur.UpdatedAt = now
	cur.Detail = detail
	if err := m.st.UpsertAlertState(ctx, cur); err != nil {
		return false, err
	}
	if cur.Level == LevelCritical || cur.Level == LevelWarning {
		return m.notify(ctx, Message{
			Level: cur.Level, DedupeKey: dedupeKey,
			Title: "[恢复] " + title, Detail: detail,
		})
	}
	return false, nil
}

// notify 通过所有启用通道推送；失败重试 3 次带退避，失败留痕（BR-7.10）。
func (m *Manager) notify(ctx context.Context, msg Message) (bool, error) {
	if len(m.notifiers) == 0 {
		return false, nil
	}
	var lastErr error
	anyOK := false
	for _, n := range m.notifiers {
		var err error
		attempts := 0
		for try := 0; try < m.maxRetry; try++ {
			attempts++
			err = n.Send(ctx, msg)
			if err == nil {
				break
			}
			lastErr = err
			if try < m.maxRetry-1 {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(retryBackoff(try)):
				}
			}
		}
		ok := err == nil
		if ok {
			anyOK = true
		}
		if m.st != nil {
			errText := ""
			if err != nil {
				errText = err.Error()
			}
			_ = m.st.InsertNotifyLog(ctx, store.NotifyLog{
				Notifier: n.Name(), DedupeKey: msg.DedupeKey, Level: msg.Level,
				Title: msg.Title, Attempts: attempts, OK: ok, Error: errText,
			})
		}
	}
	if !anyOK && lastErr != nil {
		return false, lastErr
	}
	return anyOK, nil
}

// retryBackoff 推送失败重试退避（可被测试覆盖）。
var retryBackoff = func(try int) time.Duration { return time.Duration(try+1) * 100 * time.Millisecond }

// SetRetryBackoff 测试或配置调小退避。
func SetRetryBackoff(fn func(try int) time.Duration) { retryBackoff = fn }

// NotifierAvailable 报告通知通道是否可用（BR-7.10 健康页可见）：最近一次推送是否成功。
func (m *Manager) NotifierAvailable(ctx context.Context) bool {
	if len(m.notifiers) == 0 || m.st == nil {
		return false
	}
	logs, err := m.st.ListNotifyLogs(ctx, 1)
	if err != nil || len(logs) == 0 {
		return true
	}
	return logs[0].OK
}

// ---------- 交叉验证 ----------

// CrossValidate 对比内部任务状态与外部探测结果（BR-7.4），矛盾时返回冲突详情。
func CrossValidate(internalOK, externalOK bool, internalDetail, externalDetail string) (conflict bool, detail string) {
	switch {
	case internalOK && !externalOK:
		return true, fmt.Sprintf("内部任务正常但外部探测失败：内部=%s；外部=%s", internalDetail, externalDetail)
	case !internalOK && externalOK:
		return true, fmt.Sprintf("内部任务异常但外部探测正常：内部=%s；外部=%s", internalDetail, externalDetail)
	}
	return false, ""
}

// FormatFirstFailure 把首次失败与持续时长渲染为一行（BR-7.11）。
func FormatFirstFailure(first time.Time, dur time.Duration) string {
	if first.IsZero() {
		return "无失败记录"
	}
	return fmt.Sprintf("首次失败 %s，已持续 %s", first.Format(time.RFC3339), dur.Round(time.Second))
}

// ---------- 通知适配器 ----------

// WebhookNotifier 是通用 webhook 适配器（飞书/企业微信/agent 可配 kind）。
type WebhookNotifier struct {
	name     string
	kind     string
	endpoint string
	secret   string
	post     func(ctx context.Context, endpoint, secret string, body []byte) error
}

// NewWebhookNotifier 构造 webhook 通知器。
func NewWebhookNotifier(name, kind, endpoint, secret string, post func(ctx context.Context, endpoint, secret string, body []byte) error) *WebhookNotifier {
	return &WebhookNotifier{name: name, kind: kind, endpoint: endpoint, secret: secret, post: post}
}

func (w *WebhookNotifier) Name() string { return w.name }

// Send 推送一条消息。
func (w *WebhookNotifier) Send(ctx context.Context, msg Message) error {
	if w.endpoint == "" {
		return errors.New("webhook endpoint 为空")
	}
	if w.post == nil {
		return errors.New("webhook 发送器未配置")
	}
	body := []byte(fmt.Sprintf(`{"msg_type":"text","content":{"text":"[%s] %s\n%s"}}`, strings.ToUpper(msg.Level), msg.Title, msg.Detail))
	return w.post(ctx, w.endpoint, w.secret, body)
}

// FakeNotifier 是内存通知器（测试/演练用）。
type FakeNotifier struct {
	name    string
	Sent    []Message
	FailN   int
	SendErr error
}

// NewFakeNotifier 构造假通知器。
func NewFakeNotifier(name string) *FakeNotifier { return &FakeNotifier{name: name} }

func (f *FakeNotifier) Name() string { return f.name }

// Send 记录消息；FailN>0 时先失败 FailN 次。
func (f *FakeNotifier) Send(_ context.Context, msg Message) error {
	if f.FailN > 0 {
		f.FailN--
		return errors.New("fake notifier 发送失败")
	}
	if f.SendErr != nil {
		return f.SendErr
	}
	f.Sent = append(f.Sent, msg)
	return nil
}
