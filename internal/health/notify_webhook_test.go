package health

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

func newNotifyTestManager(t *testing.T, ns ...Notifier) *Manager {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/h.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := NewManager(st, ns)
	SetRetryBackoff(func(int) time.Duration { return time.Millisecond })
	t.Cleanup(func() {
		SetRetryBackoff(func(try int) time.Duration { return time.Duration(try+1) * 100 * time.Millisecond })
	})
	return m
}

func TestWebhookNotifierContract(t *testing.T) {
	w := NewWebhookNotifier("wh", "webhook", "", "sec", nil)
	if w.Name() != "wh" {
		t.Fatalf("Name=%q", w.Name())
	}
	if err := w.Send(context.Background(), Message{Level: "critical"}); err == nil {
		t.Fatal("空 endpoint 应报错")
	}
	w.endpoint = "http://example.test/hook"
	if err := w.Send(context.Background(), Message{Level: "critical"}); err == nil {
		t.Fatal("nil post 发送器应报错")
	}
	called := 0
	w2 := NewWebhookNotifier("wh2", "webhook", "http://example.test/hook", "secret-1",
		func(_ context.Context, endpoint, secret string, body []byte) error {
			called++
			if endpoint != "http://example.test/hook" || secret != "secret-1" {
				t.Fatalf("endpoint/secret 传参错误")
			}
			var bodyObj struct {
				MsgType string `json:"msg_type"`
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(body, &bodyObj); err != nil || bodyObj.MsgType != "text" ||
				!strings.Contains(bodyObj.Content.Text, "[CRITICAL] 标题\n详情") {
				t.Fatalf("webhook body 格式不符: %s err=%v", string(body), err)
			}
			return nil
		})
	if err := w2.Send(context.Background(), Message{Level: LevelCritical, Title: "标题", Detail: "详情"}); err != nil || called != 1 {
		t.Fatalf("正常 Send 失败 called=%d err=%v", called, err)
	}
}

func TestManagerBroadcastRetryDedupeAndResolve(t *testing.T) {
	ctx := context.Background()
	f1 := NewFakeNotifier("ok-chan")
	f2 := NewFakeNotifier("bad-chan")
	f2.FailN = 10 // 每次重试 3 次都失败
	m := newNotifyTestManager(t, f1, f2)

	// Broadcast：一个通道成功一个失败，返回成功数 1、error nil。
	ok, err := m.Broadcast(ctx, Message{Level: LevelInfo, Title: "t"})
	if ok != 1 || err != nil {
		t.Fatalf("Broadcast 部分成功应返回 (1, nil)，得到 (%d, %v)", ok, err)
	}
	names := m.Notifiers()
	if len(names) != 2 || names[0] != "ok-chan" {
		t.Fatalf("Notifiers()=%v", names)
	}
	// 全失败返回 err；无通道返回 (0, nil)。
	mAllBad := newNotifyTestManager(t, NewFakeNotifier("only-bad"))
	// 新 manager 无 FailN 默认成功，用 SendErr 强制失败
	bad := NewFakeNotifier("b2")
	bad.SendErr = errors.New("always down")
	mAllBad.notifiers = []Notifier{bad}
	if n, err := mAllBad.Broadcast(ctx, Message{Title: "x"}); n != 0 || err == nil {
		t.Fatalf("Broadcast 全失败应返回错误，得到 (%d, %v)", n, err)
	}
	if n, err := NewManager(nil, nil).Broadcast(ctx, Message{Title: "x"}); n != 0 || err != nil {
		t.Fatalf("无通道 Broadcast 应为 (0,nil)，得到 (%d,%v)", n, err)
	}

	// notify 重试：前 2 次失败后第 3 次成功 → Attempts=3, OK=true 且落 notify_log。
	fRetry := NewFakeNotifier("flaky")
	fRetry.FailN = 2
	m3 := newNotifyTestManager(t, fRetry)
	m3.notifiers = []Notifier{fRetry}
	sent, err := m3.Raise(ctx, Alert{Level: LevelCritical, Key: "k1", Title: "故障A", Detail: "d"})
	if !sent || err != nil {
		t.Fatalf("重试后成功 Raise 应为 (true,nil)，得到 (%v,%v)", sent, err)
	}
	// open 期间重复 Raise 不重复推送。
	sent2, err := m3.Raise(ctx, Alert{Level: LevelCritical, Key: "k1", Title: "故障A"})
	if sent2 || err != nil {
		t.Fatalf("open 期间去重应返回 (false,nil)，得到 (%v,%v)", sent2, err)
	}
	// Resolve 推送 [恢复] 前缀消息。
	resolved, err := m3.Resolve(ctx, "k1", "故障A", "恢复详情")
	if !resolved || err != nil {
		t.Fatalf("Resolve 应推送恢复通知，得到 (%v,%v)", resolved, err)
	}
	last := fRetry.Sent[len(fRetry.Sent)-1]
	if last.Title != "[恢复] 故障A" {
		t.Fatalf("恢复通知标题=%q", last.Title)
	}
	// info 级别 Resolve 不推送。
	_ = fRetry.Sent
	before := len(fRetry.Sent)
	_, _ = m3.Raise(ctx, Alert{Level: LevelInfo, Key: "k-info", Title: "info告警"})
	beforeInfo := len(fRetry.Sent)
	res2, _ := m3.Resolve(ctx, "k-info", "info告警", "ok")
	if res2 || len(fRetry.Sent) != beforeInfo {
		t.Fatalf("info 告警 Resolve 不应推送")
	}
	if len(fRetry.Sent) <= before {
		t.Fatal("info Raise 应已推送一次")
	}

	// 持续失败：attempts=3, OK=false，NotifierAvailable=false；随后成功一次变回 true。
	bad3 := NewFakeNotifier("bad3")
	bad3.SendErr = errors.New("down")
	m4 := newNotifyTestManager(t, bad3)
	sentBad, errBad := m4.Raise(ctx, Alert{Level: LevelWarning, Key: "kb", Title: "B"})
	if sentBad || errBad == nil {
		t.Fatalf("持续失败 Raise 应返回错误，得到 (%v,%v)", sentBad, errBad)
	}
	if m4.NotifierAvailable(ctx) {
		t.Fatal("最近一次通知失败后 NotifierAvailable 应为 false")
	}
	logs, err := m4.st.ListNotifyLogs(ctx, 5)
	if err != nil || len(logs) == 0 {
		t.Fatalf("ListNotifyLogs err=%v", err)
	}
	if logs[0].Attempts != 3 || logs[0].OK || logs[0].Error == "" {
		t.Fatalf("notify_log 失败留痕错误: %+v", logs[0])
	}

	// 空通道 Manager：Raise 落库但 notify 返回 false,nil；NotifierAvailable=false。
	mEmpty := NewManager(m3.st, nil)
	if mEmpty.NotifierAvailable(ctx) {
		t.Fatal("空通道 NotifierAvailable 应为 false")
	}
	s, err := mEmpty.Raise(ctx, Alert{Key: "k-nochan", Level: LevelWarning, Title: "无通道"})
	if s || err != nil {
		t.Fatalf("空通道 Raise 应为 (false,nil)，得到 (%v,%v)", s, err)
	}
}

func TestCrossValidateAndFormatFirstFailure(t *testing.T) {
	cases := []struct {
		io, eo bool
		want   bool
	}{
		{true, true, false}, {false, false, false}, {true, false, true}, {false, true, true},
	}
	for _, c := range cases {
		got, detail := CrossValidate(c.io, c.eo, "内", "外")
		if got != c.want || (got && detail == "") {
			t.Fatalf("CrossValidate(%v,%v)=(%v,%q)", c.io, c.eo, got, detail)
		}
	}
	if s := FormatFirstFailure(time.Time{}, time.Second); s != "无失败记录" {
		t.Fatalf("零时间 FormatFirstFailure=%q", s)
	}
	now := time.Now()
	if s := FormatFirstFailure(now, 90*time.Second); !strings.Contains(s, "已持续") {
		t.Fatalf("非零时间 FormatFirstFailure=%q", s)
	}
}
