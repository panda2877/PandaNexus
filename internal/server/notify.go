// notify.go BR-7 通知通道：构造与接线（AstrBot Open API）、REST API。
//
// AstrBot 4.30 的 Open API 提供 POST /api/im/message：消息直接投递到平台会话
// （微信个人号 / QQ 官方机器人），不经过 LLM、不耗 token。
// 鉴权用带 scope=im 的 Open API Key；Key 可写在 config.yaml，或用页面绑定存进凭据库。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/health"
)

// astrBotSecretName 是 AstrBot Open API Key 在凭据库里的凭据名。
const astrBotSecretName = "astrbot_api_key"

// Alerts 返回共享的告警管理器（BR-7 通知通道已启用时带通道，否则只落 alert_state）。
// BR-5 的失效比例告警复用它，用户配好 AstrBot 后无需再改代码即可收到通知。
func (s *Server) Alerts() *health.Manager { return s.alerts }

// prepareNotifiers 构造启用的通知通道（缺 Key 或缺 umo 时跳过并记日志，不报错）。
// 无论是否启用，都会建好共享的告警管理器（s.alerts），供 guard/BR-7 复用。
func (s *Server) prepareNotifiers() {
	s.notifiers = nil
	if s.cfg.Notifier.AstrBot.Enabled {
		key := strings.TrimSpace(s.cfg.Notifier.AstrBot.APIKey)
		if key == "" && s.cred != nil {
			if k, err := s.cred.GetSecret(context.Background(), astrBotSecretName); err == nil {
				key = strings.TrimSpace(k)
			}
		}
		umo := strings.TrimSpace(s.cfg.Notifier.AstrBot.UMO)
		switch {
		case key == "":
			log.Printf("notify: astrbot 通道已启用但缺少 Open API Key（配 notifier.astrbot.api_key 或用页面绑定），跳过")
		case umo == "":
			log.Printf("notify: astrbot 通道缺少 umo（目标会话 <平台>:<会话ID>），跳过")
		default:
			n := health.NewAstrBotNotifier(health.AstrBotConfig{
				BaseURL: s.cfg.Notifier.AstrBot.BaseURL,
				APIKey:  key,
				UMO:     umo,
				Timeout: time.Duration(s.cfg.Notifier.AstrBot.TimeoutSec) * time.Second,
			})
			s.notifiers = append(s.notifiers, n)
			log.Printf("notify: astrbot 通道已启用（base=%s umo=%s）", s.cfg.Notifier.AstrBot.BaseURL, umo)
		}
	}
	s.alerts = health.NewManager(s.st, s.notifiers)
}

// registerNotifyRoutes 注册通知通道的 REST API（全部需会话）。
func (s *Server) registerNotifyRoutes() {
	s.mux.HandleFunc("GET /api/v1/notify/channels", s.withAuth(s.handleAPINotifyChannels))
	s.mux.HandleFunc("POST /api/v1/notify/astrbot/key", s.withAuth(s.handleAPINotifyAstrBotKey))
	s.mux.HandleFunc("POST /api/v1/notify/test", s.withAuth(s.handleAPINotifyTest))
	// 页面表单（提交后回 /health）
	s.mux.HandleFunc("POST /notify/astrbot/key", s.withAuth(s.handleNotifyAstrBotKeyPage))
	s.mux.HandleFunc("POST /notify/test", s.withAuth(s.handleNotifyTestPage))
}

// redirectHealth 重定向回健康页并带提示。
func redirectHealth(w http.ResponseWriter, r *http.Request, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	loc := "/health"
	if enc := q.Encode(); enc != "" {
		loc += "?" + enc
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// handleNotifyAstrBotKeyPage 页面表单：绑定 AstrBot Open API Key（存凭据库）。
func (s *Server) handleNotifyAstrBotKeyPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	key := strings.TrimSpace(r.FormValue("api_key"))
	if key == "" {
		redirectHealth(w, r, "", "api_key 不能为空")
		return
	}
	if s.cred == nil {
		redirectHealth(w, r, "", "凭据库未就绪")
		return
	}
	if err := s.cred.SetSecret(r.Context(), astrBotSecretName, key); err != nil {
		redirectHealth(w, r, "", "写入失败: "+err.Error())
		return
	}
	redirectHealth(w, r, "AstrBot Key 已存入凭据库（重启中枢后生效）", "")
}

// handleNotifyTestPage 页面表单：发一条测试消息。
func (s *Server) handleNotifyTestPage(w http.ResponseWriter, r *http.Request) {
	if s.alerts == nil || len(s.alerts.Notifiers()) == 0 {
		redirectHealth(w, r, "", "没有已配置的通知通道（检查 notifier.astrbot.enabled / api_key / umo）")
		return
	}
	ok, err := s.alerts.Broadcast(r.Context(), health.Message{
		Level:  health.LevelInfo,
		Title:  "PandaNexus 测试消息",
		Detail: "这是一条来自中枢的通知通道测试消息。收到即说明链路通了。",
	})
	if err != nil {
		redirectHealth(w, r, "", "发送失败: "+err.Error())
		return
	}
	redirectHealth(w, r, fmt.Sprintf("测试消息已投递（%d 个通道）", ok), "")
}

type notifyChannelJSON struct {
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Ready     bool   `json:"ready"`
	BaseURL   string `json:"base_url,omitempty"`
	UMO       string `json:"umo,omitempty"`
	KeySource string `json:"key_source,omitempty"` // config | credential | none
}

// notifyChannels 汇总通知通道状态（不回显 Key）。
func (s *Server) notifyChannels(ctx context.Context) []notifyChannelJSON {
	ab := s.cfg.Notifier.AstrBot
	keySource := "none"
	key := strings.TrimSpace(ab.APIKey)
	if key != "" {
		keySource = "config"
	} else if s.cred != nil {
		if k, err := s.cred.GetSecret(ctx, astrBotSecretName); err == nil && strings.TrimSpace(k) != "" {
			keySource = "credential"
		}
	}
	ready := keySource != "none" && strings.TrimSpace(ab.UMO) != ""
	return []notifyChannelJSON{{
		Name: "astrbot", Enabled: ab.Enabled, Ready: ready,
		BaseURL: ab.BaseURL, UMO: ab.UMO, KeySource: keySource,
	}}
}

// handleAPINotifyChannels 列出通知通道状态（不回显 Key）。
func (s *Server) handleAPINotifyChannels(w http.ResponseWriter, r *http.Request) {
	items := s.notifyChannels(r.Context())
	var active []string
	if s.alerts != nil {
		active = s.alerts.Notifiers()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"active":      active,
		"astrbot_url": s.cfg.Notifier.AstrBot.BaseURL,
	})
}

type astrBotKeyRequest struct {
	APIKey string `json:"api_key"`
}

// handleAPINotifyAstrBotKey 把 AstrBot Open API Key 存进凭据库（加密存储，不回显）。
func (s *Server) handleAPINotifyAstrBotKey(w http.ResponseWriter, r *http.Request) {
	if s.cred == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "凭据库未就绪"})
		return
	}
	var req astrBotKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
		return
	}
	key := strings.TrimSpace(req.APIKey)
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key 不能为空"})
		return
	}
	if err := s.cred.SetSecret(r.Context(), astrBotSecretName, key); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stored": "credential"})
}

// handleAPINotifyTest 通过已配置通道发一条测试消息（验证链路是否真的能到聊天窗口）。
func (s *Server) handleAPINotifyTest(w http.ResponseWriter, r *http.Request) {
	if s.alerts == nil || len(s.alerts.Notifiers()) == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "没有已配置的通知通道（检查 notifier.astrbot.enabled / api_key / umo）"})
		return
	}
	msg := health.Message{
		Level:  health.LevelInfo,
		Title:  "PandaNexus 测试消息",
		Detail: "这是一条来自中枢的通知通道测试消息。收到即说明链路通了。",
	}
	ok, err := s.alerts.Broadcast(r.Context(), msg)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "delivered": ok, "channels": s.alerts.Notifiers()})
}
