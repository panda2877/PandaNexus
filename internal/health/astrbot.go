package health

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AstrBotConfig 是 AstrBot Open API 通知通道的配置。
//
// AstrBot 4.30 的 Open API 提供 POST /api/im/message：把消息**直接投递**到
// 平台会话（weixin_oc 微信个人号 / qq_official QQ 官方机器人），不经过 LLM、不耗 token。
// 鉴权用带 scope 的 Open API Key（scope 选 im），JWT 走 Authorization 头。
type AstrBotConfig struct {
	BaseURL string        // AstrBot 面板地址，如 http://127.0.0.1:16185（容器内 6185）
	APIKey  string        // Open API Key（scope: im）
	UMO     string        // 目标会话：<平台名>:<会话ID>，如 weixin_oc:xxx
	Timeout time.Duration // 单次请求超时（默认 15s）
	Client  *http.Client  // 可注入（测试用）
}

// AstrBotNotifier 是走 AstrBot Open API 的通知通道。
type AstrBotNotifier struct {
	cfg    AstrBotConfig
	client *http.Client
}

// NewAstrBotNotifier 构造 AstrBot 通知通道。
func NewAstrBotNotifier(cfg AstrBotConfig) *AstrBotNotifier {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.UMO = strings.TrimSpace(cfg.UMO)
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	return &AstrBotNotifier{cfg: cfg, client: client}
}

// Name 返回通道名（BR-7 的通道标识）。
func (n *AstrBotNotifier) Name() string { return "astrbot" }

// Ready 报告通道是否具备发送条件（Key 与 umo 都齐了才发）。
func (n *AstrBotNotifier) Ready() bool {
	return n.cfg.APIKey != "" && n.cfg.UMO != ""
}

// UMO 返回目标会话标识。
func (n *AstrBotNotifier) UMO() string { return n.cfg.UMO }

// BaseURL 返回 AstrBot 面板地址。
func (n *AstrBotNotifier) BaseURL() string { return n.cfg.BaseURL }

// APIKey 返回已配置的 Open API Key（调用方自行判断是否可回显）。
func (n *AstrBotNotifier) APIKey() string { return n.cfg.APIKey }

// astrBotMessageReq 是 POST /api/im/message 的请求体。
type astrBotMessageReq struct {
	UMO     string `json:"umo"`
	Message any    `json:"message"`
	Type    string `json:"type,omitempty"`
}

// Send 投递一条告警消息。失败返回错误（调用方负责重试与留痕）。
func (n *AstrBotNotifier) Send(ctx context.Context, msg Message) error {
	if !n.Ready() {
		return fmt.Errorf("health: astrbot 通道未就绪（缺少 api_key 或 umo）")
	}
	text := FormatAlertText(msg)
	body, err := json.Marshal(astrBotMessageReq{UMO: n.cfg.UMO, Message: text, Type: "text"})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.cfg.BaseURL+"/api/im/message", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("health: astrbot 构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.cfg.APIKey)
	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("health: astrbot 投递失败: %w", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health: astrbot 返回 HTTP %d: %s", resp.StatusCode, truncateText(string(rb), 200))
	}
	return nil
}

// Bots 列出 AstrBot 当前连接的 IM 平台 id（GET /api/im/bots）。
func (n *AstrBotNotifier) Bots(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.cfg.BaseURL+"/api/im/bots", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.APIKey)
	resp, err := n.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("health: astrbot 查询 bots 失败: %w", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("health: astrbot bots 返回 HTTP %d: %s", resp.StatusCode, truncateText(string(rb), 200))
	}
	var out struct {
		BotIDs []string `json:"bot_ids"`
		Data   struct {
			BotIDs []string `json:"bot_ids"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, fmt.Errorf("health: astrbot bots 解析失败: %w", err)
	}
	if len(out.BotIDs) > 0 {
		return out.BotIDs, nil
	}
	return out.Data.BotIDs, nil
}

// FormatAlertText 把告警渲染成推送文本（等级 + 标题 + 取值来源 + 时间）。
func FormatAlertText(msg Message) string {
	var b strings.Builder
	icon := "🔵"
	switch msg.Level {
	case LevelCritical:
		icon = "🔴"
	case LevelWarning:
		icon = "🟠"
	}
	b.WriteString(icon)
	b.WriteString(" [")
	b.WriteString(msg.Level)
	b.WriteString("] ")
	b.WriteString(msg.Title)
	if d := strings.TrimSpace(msg.Detail); d != "" {
		b.WriteString("\n")
		b.WriteString(d)
	}
	b.WriteString("\nPandaNexus · ")
	b.WriteString(time.Now().Format("2006-01-02 15:04:05"))
	return b.String()
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
