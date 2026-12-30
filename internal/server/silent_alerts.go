// silent_alerts.go BR-7.5 静默故障告警接线：把共享的 health.Manager 以 health.Alerter
// 形式注入服务层（transfer / organize），避免服务层直接依赖 *server.Server。
// 使用惰性代理：prepareWeb/prepareOrganize 早于/晚于 prepareNotifiers 都能拿到最终实例。
package server

import (
	"context"
	"log"

	"pandanexus/internal/health"
)

// lazyAlerter 把 *Server.alerts 适配成 health.Alerter（调用时动态取 s.Alerts()）。
type lazyAlerter struct{ s *Server }

// alertSink 返回共享告警管理器的注入适配器（s.alerts 为 nil 时安全跳过）。
func (s *Server) alertSink() health.Alerter { return lazyAlerter{s: s} }

func (a lazyAlerter) Raise(ctx context.Context, alert health.Alert) (bool, error) {
	m := a.s.Alerts()
	if m == nil {
		return false, nil
	}
	return m.Raise(ctx, alert)
}

func (a lazyAlerter) Resolve(ctx context.Context, dedupeKey, title, detail string) (bool, error) {
	m := a.s.Alerts()
	if m == nil {
		return false, nil
	}
	return m.Resolve(ctx, dedupeKey, title, detail)
}

// raiseSilentAlert 供 server 内部回调（如 p115OnRateLimit）上报 warning 告警。
func (s *Server) raiseSilentAlert(ctx context.Context, key, title, detail string) {
	if _, err := s.alertSink().Raise(ctx, health.Alert{
		Level: health.LevelWarning, Key: key, Title: title, Detail: detail,
	}); err != nil {
		log.Printf("server: 落告警失败（%s）: %v", key, err)
	}
}
