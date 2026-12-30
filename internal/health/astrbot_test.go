package health

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestAstrBotSend 校验投递路径、鉴权头与请求体（AstrBot 4.30 的 POST /api/im/message）。
func TestAstrBotSend(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	n := NewAstrBotNotifier(AstrBotConfig{BaseURL: srv.URL, APIKey: "KEY123", UMO: "weixin_oc:wxid_abc"})
	err := n.Send(context.Background(), Message{
		Level: LevelCritical, Title: "不变量破坏 INV-2", Detail: "Policy.EnableVideoPlaybackTranscoding = true",
	})
	if err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if gotPath != "/api/im/message" {
		t.Errorf("路径 = %q, want /api/im/message", gotPath)
	}
	if gotAuth != "Bearer KEY123" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	var req struct {
		UMO     string `json:"umo"`
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal([]byte(gotBody), &req); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v (%s)", err, gotBody)
	}
	if req.UMO != "weixin_oc:wxid_abc" {
		t.Errorf("umo = %q", req.UMO)
	}
	if req.Type != "text" {
		t.Errorf("type = %q", req.Type)
	}
	if !strings.Contains(req.Message, "不变量破坏 INV-2") || !strings.Contains(req.Message, "critical") {
		t.Errorf("消息正文不完整: %q", req.Message)
	}
}

// TestAstrBotSendError 通道返回非 2xx 时必须报错（由调用方留痕与重试）。
func TestAstrBotSendError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"invalid api key"}`))
	}))
	defer srv.Close()
	n := NewAstrBotNotifier(AstrBotConfig{BaseURL: srv.URL, APIKey: "bad", UMO: "weixin_oc:x"})
	err := n.Send(context.Background(), Message{Level: LevelWarning, Title: "t"})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("应返回 401 错误，得到 %v", err)
	}
}

// TestAstrBotNotReady 没配 key 或 umo 时不发送。
func TestAstrBotNotReady(t *testing.T) {
	n := NewAstrBotNotifier(AstrBotConfig{BaseURL: "http://127.0.0.1:1", APIKey: "", UMO: "weixin_oc:x"})
	if n.Ready() {
		t.Error("缺 key 时不应就绪")
	}
	if err := n.Send(context.Background(), Message{Level: LevelInfo, Title: "t"}); err == nil {
		t.Error("未就绪时 Send 应报错")
	}
}

// TestAstrBotBots 解析 GET /api/im/bots 的 bot 列表。
func TestAstrBotBots(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/im/bots" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"bot_ids":["weixin_personal_avab","default_1906836264"]}`))
	}))
	defer srv.Close()
	n := NewAstrBotNotifier(AstrBotConfig{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})
	bots, err := n.Bots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bots) != 2 || bots[0] != "weixin_personal_avab" {
		t.Errorf("bots = %v", bots)
	}
}

// TestFormatAlertText 告警文本要含等级、标题与取值来源。
func TestFormatAlertText(t *testing.T) {
	txt := FormatAlertText(Message{Level: LevelCritical, Title: "不变量破坏 INV-1", Detail: "LibraryOptions.EnableRealtimeMonitor = true"})
	for _, want := range []string{"critical", "不变量破坏 INV-1", "EnableRealtimeMonitor"} {
		if !strings.Contains(txt, want) {
			t.Errorf("告警文本缺少 %q: %s", want, txt)
		}
	}
}
