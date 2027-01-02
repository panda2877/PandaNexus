package auth

import (
	"fmt"
	"testing"
	"time"
)

// TestAuthenticateLockDoSNotExtended 验证锁定期内的拒绝尝试不刷新锁定起点、不增加失败计数，
// 原始锁定期满后合法用户用正确密码仍可登录；期满后再次真实错密仍能触发新一轮退避锁定。
func TestAuthenticateLockDoSNotExtended(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := base
	const (
		lockWindow = 15 * time.Minute
		maxFails   = 3
	)
	svc := newTestAuthService(t, Config{
		SessionTTL: time.Hour,
		LockWindow: lockWindow,
		LockMax:    24 * time.Hour,
		MaxFails:   maxFails,
		Now:        func() time.Time { return now },
	})
	ctx := t.Context()
	if err := svc.CreateAccount(ctx, "panda", "Password123"); err != nil {
		t.Fatal(err)
	}

	const attackerIP = "203.0.113.10"
	// 前 MaxFails 次真实错密返回 ErrInvalidCredentials 并触发首档锁定。
	for i := 0; i < maxFails; i++ {
		if _, err := svc.Authenticate(ctx, "panda", "wrong", attackerIP, "ua"); err != ErrInvalidCredentials {
			t.Fatalf("real fail #%d err=%v, want ErrInvalidCredentials", i+1, err)
		}
		now = now.Add(time.Second)
	}
	lastRealFail := now.Add(-time.Second)

	// 锁定期内连续 50 次尝试（同一攻击 IP 或换 IP 均不应续期）：全部 ErrTooManyAttempts。
	for i := 0; i < 50; i++ {
		now = base.Add(time.Duration(i+1) * (14 * time.Minute / 50))
		ip := attackerIP
		if i%2 == 1 {
			ip = fmt.Sprintf("198.51.100.%d", i+1)
		}
		if _, err := svc.Authenticate(ctx, "panda", "wrong", ip, "ua"); err != ErrTooManyAttempts {
			t.Fatalf("locked attempt #%d err=%v, want ErrTooManyAttempts", i+1, err)
		}
	}

	// 失败计数仍为 maxFails，锁定起点仍为第 maxFails 次真实错密时间。
	since := now.Add(-24 * time.Hour)
	fails, err := svc.st.CountRecentLoginFailures(ctx, "panda", attackerIP, since)
	if err != nil {
		t.Fatal(err)
	}
	if fails != maxFails {
		t.Fatalf("fails=%d after 50 locked attempts, want %d", fails, maxFails)
	}
	last, ok, err := svc.st.LatestLoginFailureAt(ctx, "panda", attackerIP)
	if err != nil || !ok {
		t.Fatalf("LatestLoginFailureAt ok=%v err=%v", ok, err)
	}
	if !last.Equal(lastRealFail) {
		t.Fatalf("LatestLoginFailureAt=%v, want %v (must not be refreshed by locked attempts)", last, lastRealFail)
	}

	// 日志落库校验：锁定拒绝 locked=true，真实错密与成功登录 locked=false。
	logs, err := svc.st.ListLoginLogs(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	lockedCount, realFailCount := 0, 0
	for _, l := range logs {
		if l.OK {
			if l.Locked {
				t.Fatalf("ok log must not have Locked=true: %+v", l)
			}
			continue
		}
		if l.Locked {
			lockedCount++
		} else {
			realFailCount++
		}
	}
	if lockedCount != 50 || realFailCount != maxFails {
		t.Fatalf("log counts locked=%d realFail=%d, want 50 and %d", lockedCount, realFailCount, maxFails)
	}

	// 原始首档锁定时长 + 1 秒后，即使期间有锁定拒绝尝试，合法用户正确密码登录成功并创建会话。
	now = lastRealFail.Add(lockWindow + time.Second)
	tok, err := svc.Authenticate(ctx, "panda", "Password123", "192.0.2.50", "ua")
	if err != nil || tok == "" {
		t.Fatalf("legit login after original lock expired: err=%v tok=%q", err, tok)
	}
	sess, ok := svc.Verify(ctx, tok)
	if !ok || sess.Username != "panda" {
		t.Fatalf("Verify session ok=%v sess=%+v", ok, sess)
	}

	// 锁定期过后再次真实错密达到阈值 → 新一轮锁定与指数退避（第 4 次真实失败 → 30 分钟档）。
	now = lastRealFail.Add(lockWindow + 2*time.Second)
	if _, err := svc.Authenticate(ctx, "panda", "wrong", attackerIP, "ua"); err != ErrInvalidCredentials {
		t.Fatalf("post-lock real wrong password err=%v, want ErrInvalidCredentials", err)
	}
	fourthFailAt := now
	if _, err := svc.Authenticate(ctx, "panda", "Password123", "192.0.2.51", "ua"); err != ErrTooManyAttempts {
		t.Fatalf("second lock tier should reject correct password: err=%v", err)
	}
	// 15 分钟 < 30 分钟档，仍处于锁定。
	now = fourthFailAt.Add(15 * time.Minute)
	if _, err := svc.Authenticate(ctx, "panda", "Password123", "192.0.2.52", "ua"); err != ErrTooManyAttempts {
		t.Fatalf("second lock tier should last 30m, got err=%v", err)
	}
	// 超过 30 分钟档后放行。
	now = fourthFailAt.Add(30*time.Minute + time.Second)
	if tok, err := svc.Authenticate(ctx, "panda", "Password123", "192.0.2.53", "ua"); err != nil || tok == "" {
		t.Fatalf("after 30m tier login err=%v tok=%q", err, tok)
	}
}

// TestAuthenticateUsernameSprayFromRotatingIPs 验证攻击者换不同 IP 但同一 username 刷锁不能无限续期；
// 纯同 IP 换不同 username 爆破仍按 (username OR ip) 口径受限。
func TestAuthenticateUsernameSprayFromRotatingIPs(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc := newTestAuthService(t, Config{
		SessionTTL: time.Hour, LockWindow: 10 * time.Minute, LockMax: 24 * time.Hour, MaxFails: 3,
		Now: func() time.Time { return now },
	})
	ctx := t.Context()
	if err := svc.CreateAccount(ctx, "panda", "Password123"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		ip := fmt.Sprintf("203.0.113.%d", i+1)
		if _, err := svc.Authenticate(ctx, "panda", "bad", ip, "ua"); err != ErrInvalidCredentials {
			t.Fatalf("spray fail #%d err=%v", i+1, err)
		}
	}
	thirdFailAt := now

	// 换 50 个不同 IP 对同一账号尝试：全部锁定拒绝且不增加失败计数。
	for i := 0; i < 50; i++ {
		now = thirdFailAt.Add(time.Duration(i) * 5 * time.Second)
		ip := fmt.Sprintf("203.0.113.%d", 100+i)
		if _, err := svc.Authenticate(ctx, "panda", "bad", ip, "ua"); err != ErrTooManyAttempts {
			t.Fatalf("rotating IP attempt #%d err=%v, want ErrTooManyAttempts", i+1, err)
		}
	}
	fails, err := svc.st.CountRecentLoginFailures(ctx, "panda", "198.51.100.200", now.Add(-time.Hour))
	if err != nil || fails != 3 {
		t.Fatalf("username fails=%d err=%v, want 3", fails, err)
	}

	// 原始锁定 10 分钟到期后正常登录。
	now = thirdFailAt.Add(10*time.Minute + time.Second)
	if tok, err := svc.Authenticate(ctx, "panda", "Password123", "192.0.2.99", "ua"); err != nil || tok == "" {
		t.Fatalf("login after lock expiry with rotating attacker IPs failed: err=%v", err)
	}

	// 纯同 IP 换不同 username：仍按 IP 维度触发锁定。
	svc2 := newTestAuthService(t, Config{
		SessionTTL: time.Hour, LockWindow: 10 * time.Minute, LockMax: 24 * time.Hour, MaxFails: 3,
		Now: func() time.Time { return now },
	})
	if err := svc2.CreateAccount(ctx, "panda", "Password123"); err != nil {
		t.Fatal(err)
	}
	const sameIP = "192.0.2.200"
	for i := 0; i < 3; i++ {
		u := fmt.Sprintf("nobody%d", i)
		if _, err := svc2.Authenticate(ctx, u, "bad", sameIP, "ua"); err != ErrInvalidCredentials {
			t.Fatalf("different username #%d err=%v", i, err)
		}
	}
	if _, err := svc2.Authenticate(ctx, "panda", "Password123", sameIP, "ua"); err != ErrTooManyAttempts {
		t.Fatalf("same IP different username brute force should lock IP: err=%v", err)
	}
}
