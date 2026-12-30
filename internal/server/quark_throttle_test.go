package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"pandanexus/internal/health"
	"pandanexus/internal/transfer"
)

// BR-R1：夸克命中风控 → 升级 account_cooldown("quark") 档位、标凭据 rate_limited、落 warning 告警
// （告警键与 transfer.rateLimitAlertKey("quark") 一致，避免同一账号两套键互不去重）。
func TestQuarkOnRateLimitEscalatesAndAlerts(t *testing.T) {
	ctx := context.Background()
	srv, st := newSilentAlertTestServer(t)

	if srv.quarkInCooldown(ctx) {
		t.Fatalf("初始不应在冷却")
	}
	srv.quarkOnRateLimit(ctx, errors.New("HTTP 429 too many"))
	if !srv.quarkInCooldown(ctx) {
		t.Fatalf("命中风控后应在冷却")
	}
	a, err := st.GetAlertState(ctx, alertKeyRateLimitQuark)
	if err != nil {
		t.Fatalf("GetAlertState: %v", err)
	}
	if a.State != "open" || a.Level != health.LevelWarning {
		t.Fatalf("夸克限流告警应为 open/warning: %+v", a)
	}
	lvl, until, err := st.GetAccountCooldown(ctx, "quark")
	if err != nil || lvl != 1 || !until.After(time.Now()) {
		t.Fatalf("冷却档位应升到 1 且未到期: lvl=%d until=%v err=%v", lvl, until, err)
	}

	// 再命中一次 → 档位递增（同一告警键保持 open）。
	srv.quarkOnRateLimit(ctx, errors.New("操作频繁"))
	if lvl2, _, _ := st.GetAccountCooldown(ctx, "quark"); lvl2 != 2 {
		t.Fatalf("第二次应升到 2 档: %d", lvl2)
	}

	// 冷却档位封顶在共享阶梯长度（60s/5m/15m/30m）。
	for i := 0; i < len(transfer.RateLimitCooldown)+3; i++ {
		srv.quarkOnRateLimit(ctx, errors.New("429"))
	}
	if lvlN, _, _ := st.GetAccountCooldown(ctx, "quark"); lvlN != len(transfer.RateLimitCooldown) {
		t.Fatalf("档位应封顶在 %d: %d", len(transfer.RateLimitCooldown), lvlN)
	}
}

// 夸克健康探测与配额探测共享 account_cooldown("quark") 与同一个 Pacer：
// 冷却中健康探测直接 no_signal 且不发请求；Pacer 懒构造且唯一。
func TestQuarkHealthProbeSkipsInCooldownAndSharesPacer(t *testing.T) {
	ctx := context.Background()
	srv, st := newTestServer(t)
	srv.cfg.Netdisk.QuarkCookie = "c=1"

	if err := st.SetAccountCooldown(ctx, "quark", 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	called := false
	orig := quarkProbeFn
	defer func() { quarkProbeFn = orig }()
	quarkProbeFn = func(context.Context, *http.Client, string) (bool, string, error) {
		called = true
		return true, "ok", nil
	}
	res := srv.quarkProbe(time.Second)(ctx)
	if res.Result != health.ResultNoSignal {
		t.Fatalf("冷却中应为 no_signal: %+v", res)
	}
	if called {
		t.Fatalf("冷却中不应发起夸克探测请求")
	}

	if srv.quarkPacer() != srv.quarkPacer() {
		t.Fatalf("quarkPacer 应返回同一共享实例")
	}
}
