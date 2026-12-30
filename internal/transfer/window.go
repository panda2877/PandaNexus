package transfer

import (
	"fmt"
	"strings"
	"time"

	// 内嵌时区库：night_window_tz 用 time.LoadLocation，不依赖宿主是否装 tzdata
	// （本包可能被不经 cmd/pandanexus/main.go 的二进制引用）。
	_ "time/tzdata"
)

// NightWindow 是「夜间执行窗口」（默认服务器本地时区，可用 night_window_tz 指定；
// BR-2 可选增强 / BR-R1 风控优先）：
// 窗口外 worker 不启动新任务，任务留在 pending，到点自动开始；已在执行的任务跑完当前文件后
// 下一轮不再启动新任务。空字符串 = 不限制（默认）。
//
// 格式 "HH:MM-HH:MM"，支持跨午夜（如 "23:00-06:00" 表示 23:00 到次日 06:00）。
type NightWindow struct {
	Enabled bool
	Start   time.Duration // 自当日 00:00 起的时长（分钟精度）
	End     time.Duration
	// Loc 是窗口判定的时区（nil = 服务器本地时区）。服务器多为 UTC，
	// 面向用户的「02:00-08:00」通常指北京时间，故用 night_window_tz 显式指定。
	Loc *time.Location
}

// ParseNightWindow 解析 "HH:MM-HH:MM"；空串返回未启用的窗口（不限制）。
func ParseNightWindow(s string) (NightWindow, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return NightWindow{}, nil
	}
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return NightWindow{}, fmt.Errorf("夜间窗口格式应为 HH:MM-HH:MM，收到 %q", s)
	}
	start, err := parseClock(parts[0])
	if err != nil {
		return NightWindow{}, err
	}
	end, err := parseClock(parts[1])
	if err != nil {
		return NightWindow{}, err
	}
	if start == end {
		return NightWindow{}, fmt.Errorf("夜间窗口起止时间相同: %q", s)
	}
	return NightWindow{Enabled: true, Start: start, End: end}, nil
}

func parseClock(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("夜间窗口时间应为 HH:MM（24 小时制），收到 %q", s)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// ParseNightWindowIn 解析 "HH:MM-HH:MM" 并指定判定时区（IANA 名，如 "Asia/Shanghai"；空 = 服务器本地时区）。
func ParseNightWindowIn(s, tz string) (NightWindow, error) {
	w, err := ParseNightWindow(s)
	if err != nil {
		return NightWindow{}, err
	}
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return w, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return NightWindow{}, fmt.Errorf("夜间窗口时区非法 %q: %w", tz, err)
	}
	w.Loc = loc
	return w, nil
}

// Contains 判断 t 是否在窗口内（按窗口时区，nil 为服务器本地时区）；未启用时恒为 true（不限制）。
func (w NightWindow) Contains(t time.Time) bool {
	if !w.Enabled {
		return true
	}
	loc := w.Loc
	if loc == nil {
		loc = time.Local
	}
	lt := t.In(loc)
	cur := time.Duration(lt.Hour())*time.Hour + time.Duration(lt.Minute())*time.Minute + time.Duration(lt.Second())*time.Second
	if w.Start < w.End {
		return cur >= w.Start && cur < w.End
	}
	// 跨午夜：如 23:00-06:00
	return cur >= w.Start || cur < w.End
}

// String 返回规范化的 "HH:MM-HH:MM"；未启用返回空串。
func (w NightWindow) String() string {
	if !w.Enabled {
		return ""
	}
	f := func(d time.Duration) string {
		return fmt.Sprintf("%02d:%02d", int(d/time.Hour), int(d/time.Minute)%60)
	}
	return f(w.Start) + "-" + f(w.End)
}
