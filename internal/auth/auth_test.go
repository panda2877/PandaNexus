package auth

import (
	"path/filepath"
	"testing"
	"time"

	"pandanexus/internal/store"
)

func newTestAuthService(t *testing.T, cfg Config) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return NewService(st, cfg)
}

// TestDefaultExposuresAddr 验证入口暴露面按实际监听地址取值并判定公网可见性，
// 同时保持旧调用（纯端口字符串）兼容。
func TestDefaultExposuresAddr(t *testing.T) {
	// 线上形态：gateway.addr=0.0.0.0:8080，server.addr=127.0.0.1:8081。
	exps := DefaultExposures("0.0.0.0:8080", "127.0.0.1:8096", "22")
	byName := map[string]ExposureItem{}
	for _, e := range exps {
		byName[e.Service] = e
	}
	entry := byName["pandanexus entry"]
	if entry.Addr != "0.0.0.0:8080" || !entry.PublicVisible {
		t.Fatalf("entry=%+v want addr=0.0.0.0:8080 public=true", entry)
	}
	if via := byName["emby (via entry /emby)"]; !via.PublicVisible {
		t.Fatalf("emby via entry should be public: %+v", via)
	}
	emby := byName["emby native"]
	if emby.Addr != "127.0.0.1:8096" || emby.PublicVisible {
		t.Fatalf("emby native=%+v want addr=127.0.0.1:8096 public=false", emby)
	}
	if ssh := byName["ssh"]; ssh.Addr != "0.0.0.0:22" || ssh.PublicVisible {
		t.Fatalf("ssh=%+v want addr=0.0.0.0:22 public=false", ssh)
	}

	// 回环入口（单进程/仅本地监听）：入口与 /emby 路径都不标公网可见。
	local := DefaultExposures("127.0.0.1:8081", "127.0.0.1:8096", "22")
	for _, e := range local {
		if e.Service == "pandanexus entry" && (e.Addr != "127.0.0.1:8081" || e.PublicVisible) {
			t.Fatalf("local entry=%+v", e)
		}
		if e.Service == "emby (via entry /emby)" && e.PublicVisible {
			t.Fatalf("local emby via entry should not be public: %+v", e)
		}
	}

	// 兼容旧调用：只传端口。
	legacy := DefaultExposures("8080", "8096", "22")
	if legacy[0].Addr != "0.0.0.0:8080" || !legacy[0].PublicVisible {
		t.Fatalf("legacy entry=%+v", legacy[0])
	}
}

// TestAuthenticateExponentialBackoff 验证 BR-10.7 指数退避：
// 达到 MaxFails 后按 LockWindow × 2^(fails-MaxFails) 逐级延长锁定，封顶 LockMax。
func TestAuthenticateExponentialBackoff(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc := newTestAuthService(t, Config{
		SessionTTL: time.Hour,
		LockWindow: 15 * time.Minute,
		LockMax:    24 * time.Hour,
		MaxFails:   3,
		Now:        func() time.Time { return now },
	})
	ctx := t.Context()
	if err := svc.CreateAccount(ctx, "panda", "Password123"); err != nil {
		t.Fatal(err)
	}

	// 3 次失败触发首档 15 分钟锁定。
	for i := 0; i < 3; i++ {
		if _, err := svc.Authenticate(ctx, "panda", "wrong", "10.0.0.1", "ua"); err != ErrInvalidCredentials {
			t.Fatalf("fail #%d err=%v", i+1, err)
		}
	}

	// 首个 15 分钟档到期后再次失败 → 进入 30 分钟档（4 次失败）。
	now = now.Add(16 * time.Minute)
	if _, err := svc.Authenticate(ctx, "panda", "wrong", "10.0.0.1", "ua"); err != ErrInvalidCredentials {
		t.Fatalf("after first lock err=%v", err)
	}

	// 20 分钟后仍在 30 分钟档内 → 正确口令也被拒绝。
	now = now.Add(20 * time.Minute)
	if _, err := svc.Authenticate(ctx, "panda", "Password123", "10.0.0.1", "ua"); err != ErrTooManyAttempts {
		t.Fatalf("backoff locked err=%v", err)
	}

	// 上一步锁定拒绝记 locked=1，不增加真实失败次数（仍为 fails=4 → 30 分钟档）；
	// 距第 4 次真实失败已过去 81 分钟（>30 分钟），正确口令可登录。
	now = now.Add(61 * time.Minute)
	tok, err := svc.Authenticate(ctx, "panda", "Password123", "10.0.0.1", "ua")
	if err != nil || tok == "" {
		t.Fatalf("after backoff err=%v tok=%q", err, tok)
	}
}

func TestLockDurationCap(t *testing.T) {
	svc := NewService(nil, Config{LockWindow: 15 * time.Minute, LockMax: 24 * time.Hour, MaxFails: 3})
	if got := svc.lockDuration(3); got != 15*time.Minute {
		t.Fatalf("fails=3 got=%v", got)
	}
	if got := svc.lockDuration(4); got != 30*time.Minute {
		t.Fatalf("fails=4 got=%v", got)
	}
	if got := svc.lockDuration(100); got != 24*time.Hour {
		t.Fatalf("fails=100 got=%v want cap 24h", got)
	}
}
