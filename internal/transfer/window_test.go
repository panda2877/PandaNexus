package transfer

import (
	"context"
	"testing"
	"time"

	"pandanexus/internal/config"
)

func TestParseNightWindow(t *testing.T) {
	// 空串 → 未启用（不限制）
	w, err := ParseNightWindow("")
	if err != nil || w.Enabled {
		t.Fatalf("空串应返回未启用窗口: %+v err=%v", w, err)
	}
	if !w.Contains(time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)) {
		t.Fatal("未启用窗口应恒为 true")
	}
	// 普通窗口 02:00-07:00
	w, err = ParseNightWindow("02:00-07:00")
	if err != nil || !w.Enabled || w.String() != "02:00-07:00" {
		t.Fatalf("解析 02:00-07:00 失败: %+v err=%v", w, err)
	}
	cases := []struct {
		h, m int
		want bool
	}{
		{1, 59, false}, {2, 0, true}, {4, 30, true}, {6, 59, true}, {7, 0, false}, {12, 0, false},
	}
	for _, c := range cases {
		got := w.Contains(time.Date(2026, 1, 1, c.h, c.m, 0, 0, time.Local))
		if got != c.want {
			t.Errorf("02:00-07:00 在 %02d:%02d 应为 %v，实际 %v", c.h, c.m, c.want, got)
		}
	}
	// 跨午夜窗口 23:00-06:00
	w, err = ParseNightWindow("23:00-06:00")
	if err != nil || w.String() != "23:00-06:00" {
		t.Fatalf("解析 23:00-06:00 失败: %+v err=%v", w, err)
	}
	cases = []struct {
		h, m int
		want bool
	}{
		{22, 59, false}, {23, 0, true}, {23, 59, true}, {0, 0, true}, {5, 59, true}, {6, 0, false}, {12, 0, false},
	}
	for _, c := range cases {
		got := w.Contains(time.Date(2026, 1, 1, c.h, c.m, 0, 0, time.Local))
		if got != c.want {
			t.Errorf("23:00-06:00 在 %02d:%02d 应为 %v，实际 %v", c.h, c.m, c.want, got)
		}
	}
	// 非法格式
	for _, bad := range []string{"02:00", "02:00-02:00", "aa:bb-07:00", "02:00-25:00"} {
		if _, err := ParseNightWindow(bad); err == nil {
			t.Errorf("非法窗口 %q 应报错", bad)
		}
	}
}

// TestRunOnceRespectsNightWindow 确认夜间窗口外不启动新任务（任务留在 pending，到点自动开始）。
func TestRunOnceRespectsNightWindow(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	cred := newTestCred(t, st)
	p := &fakeP115{}
	q := &fakeQuark{files: []ShareFile{{Path: "a.mkv", Size: 10}}}
	// 窗口 02:00-07:00，当前时间 12:00（窗口外）
	win, err := ParseNightWindow("02:00-07:00")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	svc := newTestService(st, cred, p, q, sliceDownloader([]byte("0123456789")), func(c *Config) {
		c.NightWindow = win
		c.Now = func() time.Time { return now }
	})
	tk, _, err := svc.Submit(ctx, "https://pan.quark.cn/s/w1", "/待整理", "crosspan")
	if err != nil {
		t.Fatal(err)
	}
	if svc.InNightWindow() {
		t.Fatal("12:00 应在窗口外")
	}
	if n, err := svc.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("窗口外不应处理任务: n=%d err=%v", n, err)
	}
	tasks, err := st.ListTransferTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != tk.ID || tasks[0].State != "pending" {
		t.Fatalf("窗口外任务应保持 pending: %+v", tasks)
	}
	// 到点（03:00）自动开始
	now = time.Date(2026, 1, 1, 3, 0, 0, 0, time.Local)
	if !svc.InNightWindow() {
		t.Fatal("03:00 应在窗口内")
	}
	if n, err := svc.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("窗口内应处理任务: n=%d err=%v", n, err)
	}
	tasks, _ = st.ListTransferTasks(ctx, 10)
	if len(tasks) != 1 || tasks[0].State != "done" {
		t.Fatalf("窗口内任务应完成: %+v", tasks)
	}
}

// TestFromConfigNightWindow 确认配置映射（config.Transfer.NightWindow → transfer.Config.NightWindow）。
func TestFromConfigNightWindow(t *testing.T) {
	cfg := FromConfig(config.Transfer{NightWindow: "23:00-06:00"}, config.Netdisk{})
	if !cfg.NightWindow.Enabled || cfg.NightWindow.String() != "23:00-06:00" {
		t.Fatalf("NightWindow 未从配置映射: %+v", cfg.NightWindow)
	}
	cfg = FromConfig(config.Transfer{NightWindow: ""}, config.Netdisk{})
	if cfg.NightWindow.Enabled {
		t.Fatalf("空配置应为未启用: %+v", cfg.NightWindow)
	}
}

// TestNightWindowWithTimezone 确认窗口按指定时区判定（服务器 UTC 时写北京时间窗口）。
func TestNightWindowWithTimezone(t *testing.T) {
	w, err := ParseNightWindowIn("02:00-08:00", "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	// 北京时间 02:00 = UTC 18:00（前一天）
	if !w.Contains(time.Date(2026, 1, 1, 18, 0, 0, 0, time.UTC)) {
		t.Fatal("UTC 18:00 应为北京时间 02:00，在窗口内")
	}
	if w.Contains(time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)) {
		t.Fatal("UTC 03:00 应为北京时间 11:00，不在窗口内")
	}
	if w.Contains(time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)) {
		t.Fatal("UTC 00:30 应为北京时间 08:30，不在窗口内")
	}
	if w.Contains(time.Date(2026, 1, 1, 17, 59, 0, 0, time.UTC)) {
		t.Fatal("UTC 17:59 应为北京时间 01:59，不在窗口内")
	}
	if _, err := ParseNightWindowIn("02:00-08:00", "Not/AZone"); err == nil {
		t.Fatal("非法时区应报错")
	}
}
