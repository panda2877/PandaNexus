// Package auth 实现 BR-10 统一入口与认证：单账号 + 密码 + 会话 cookie、登录失败限速与日志、
// 暴露面清单。/api/* 与 / 需要会话；/emby/* 由 Emby 自己认证，入口层放行。
package auth

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"pandanexus/internal/store"
)

// 错误定义。
var (
	ErrInvalidCredentials = errors.New("auth: 用户名或密码错误")
	ErrTooManyAttempts    = errors.New("auth: 登录失败次数过多，已临时锁定")
	ErrNoAccount          = errors.New("auth: 尚未创建账号")
)

const (
	pbkdf2Iter = 120_000
	pbkdf2Key  = 32
	SaltBytes  = 16
)

// Config 是认证参数。
type Config struct {
	SessionTTL time.Duration // 会话有效期，默认 7 天
	LockWindow time.Duration // 失败统计窗口（也是首档锁定/退避基数），默认 15 分钟
	LockMax    time.Duration // 指数退避封顶，默认 24 小时；<=0 时使用 24 小时
	MaxFails   int           // 窗口内允许失败次数，默认 5
	Now        func() time.Time
}

// Service 是认证服务。
type Service struct {
	st  *store.Store
	cfg Config
}

// NewService 构造认证服务。
func NewService(st *store.Store, cfg Config) *Service {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 7 * 24 * time.Hour
	}
	if cfg.LockWindow <= 0 {
		cfg.LockWindow = 15 * time.Minute
	}
	if cfg.MaxFails <= 0 {
		cfg.MaxFails = 5
	}
	if cfg.LockMax <= 0 {
		cfg.LockMax = 24 * time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{st: st, cfg: cfg}
}

// HashPassword 用 pbkdf2-HMAC-SHA256 派生口令哈希。
func HashPassword(password, saltB64 string) (string, string, error) {
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil || len(salt) == 0 {
		salt = make([]byte, SaltBytes)
		if _, err := rand.Read(salt); err != nil {
			return "", "", err
		}
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, pbkdf2Key)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(salt), nil
}

// CreateAccount 创建/重置单账号（首次登录建议改密，MustChange=true）。
func (s *Service) CreateAccount(ctx context.Context, username, password string) error {
	if username == "" || len(password) < 8 {
		return errors.New("auth: 用户名必填且口令至少 8 位")
	}
	hash, salt, err := HashPassword(password, "")
	if err != nil {
		return err
	}
	return s.st.UpsertAccount(ctx, store.Account{
		Username: username, PWHash: hash, PWSalt: salt, MustChange: false,
	})
}

// HasAccount 是否已有账号。
func (s *Service) HasAccount(ctx context.Context) bool {
	if s.st == nil {
		return false
	}
	n, err := s.st.CountAccounts(ctx)
	return err == nil && n > 0
}

// Authenticate 校验口令，成功创建会话并记登录日志；失败限速（BR-10.7）。
//
// 限速口径：同 IP 或同账号在 LockWindow 内的真实密码错误次数达到 MaxFails 后进入临时锁定；
// 锁定期满后再次真实失败按失败次数指数退避（LockWindow × 2^(fails-MaxFails)，封顶 LockMax），
// 锁定起点为最近一次真实密码错误时间。锁定期内被拒绝的尝试记 locked=1 日志，
// 不计入失败次数、不刷新锁定起点，防止攻击者持续续期锁定。
func (s *Service) Authenticate(ctx context.Context, username, password, ip, ua string) (string, error) {
	now := s.cfg.Now()
	logAttempt := func(ok, locked bool) {
		_ = s.st.InsertLoginLog(ctx, store.LoginLog{
			Username: username, IP: ip, UA: ua, OK: ok, Locked: locked && !ok,
			CreatedAt: now.UTC().Format(time.RFC3339Nano),
		})
	}
	// 退避统计窗口取 LockMax（默认 24h），保证超过 LockWindow 的连续失败仍能逐级延长锁定；
	// 是否仍处于锁定期由「最近一次真实密码错误时间 + 当前档位锁定时长」决定。
	window := s.cfg.LockMax
	if window < s.cfg.LockWindow {
		window = s.cfg.LockWindow
	}
	fails, _ := s.st.CountRecentLoginFailures(ctx, username, ip, now.Add(-window))
	if fails >= s.cfg.MaxFails {
		lockDur := s.lockDuration(fails)
		last, ok, err := s.st.LatestLoginFailureAt(ctx, username, ip)
		if err != nil || ok {
			if err != nil || !ok || now.Sub(last) < lockDur {
				logAttempt(false, true)
				return "", ErrTooManyAttempts
			}
		}
	}
	acc, err := s.st.GetAccount(ctx, username)
	if err != nil {
		logAttempt(false, false)
		return "", ErrInvalidCredentials
	}
	hash, _, err := HashPassword(password, acc.PWSalt)
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(acc.PWHash)) != 1 {
		logAttempt(false, false)
		return "", ErrInvalidCredentials
	}
	token, err := randomToken(32)
	if err != nil {
		return "", err
	}
	logAttempt(true, false)
	if err := s.st.CreateSession(ctx, store.Session{
		Token: token, Username: username,
		ExpiresAt: now.Add(s.cfg.SessionTTL).UTC().Format(time.RFC3339),
	}); err != nil {
		return "", err
	}
	return token, nil
}

// lockDuration 计算指数退避档位的锁定时长：LockWindow × 2^(fails-MaxFails)，封顶 LockMax。
func (s *Service) lockDuration(fails int) time.Duration {
	extra := fails - s.cfg.MaxFails
	if extra < 0 {
		extra = 0
	}
	if extra > 12 { // 防止位移溢出；正常早已被 LockMax 封顶
		extra = 12
	}
	d := s.cfg.LockWindow
	for i := 0; i < extra; i++ {
		if d >= s.cfg.LockMax {
			return s.cfg.LockMax
		}
		d *= 2
	}
	if d > s.cfg.LockMax {
		d = s.cfg.LockMax
	}
	return d
}

// Verify 校验会话 cookie。
func (s *Service) Verify(ctx context.Context, token string) (store.Session, bool) {
	if token == "" {
		return store.Session{}, false
	}
	sess, err := s.st.GetSession(ctx, token)
	if err != nil {
		return store.Session{}, false
	}
	exp, err := time.Parse(time.RFC3339, sess.ExpiresAt)
	if err != nil || s.cfg.Now().After(exp) {
		_ = s.st.DeleteSession(ctx, token)
		return store.Session{}, false
	}
	return sess, true
}

// Logout 注销会话。
func (s *Service) Logout(ctx context.Context, token string) error {
	return s.st.DeleteSession(ctx, token)
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ---------- 暴露面清单（BR-10.5） ----------

// ExposureItem 是暴露面条目。
type ExposureItem = store.ExposureItem

// DefaultExposures 返回默认暴露面清单：只开中枢入口一个口；Emby 原生、SSH 等不公网暴露。
//
// entryAddr / embyAddr / sshAddr 是完整监听地址（host:port）；为兼容旧调用也接受纯端口
// （如 "8080"），此时按各自默认绑定主机补全（入口/SSH 为 0.0.0.0，Emby 为 127.0.0.1）。
// 「是否公网可见」按实际监听地址判定：回环地址不对外；入口由 gateway.addr 决定（0.0.0.0 视为对外）。
func DefaultExposures(entryAddr string, embyAddr string, sshAddr string) []store.ExposureItem {
	entry := normalizeExposureAddr(entryAddr, "0.0.0.0", "8080")
	emby := normalizeExposureAddr(embyAddr, "127.0.0.1", "8096")
	ssh := normalizeExposureAddr(sshAddr, "0.0.0.0", "22")
	entryPublic := listenAddrPublic(entry)
	embyPublic := listenAddrPublic(emby)
	return []store.ExposureItem{
		{Service: "pandanexus entry", Addr: entry, PublicVisible: entryPublic, AuthState: "central-session", RiskLevel: "medium"},
		{Service: "emby (via entry /emby)", Addr: "entry/emby", PublicVisible: entryPublic, AuthState: "emby-native", RiskLevel: "medium"},
		{Service: "emby native", Addr: emby, PublicVisible: embyPublic, AuthState: "emby-native", RiskLevel: "low"},
		// BR-10.6：SSH 仅对局域网开放、不经 frp 暴露，因此「公网可见」恒为 false。
		{Service: "ssh", Addr: ssh, PublicVisible: false, AuthState: "key/password", RiskLevel: "medium"},
	}
}

// normalizeExposureAddr 把地址归一为 host:port；空值/纯端口/不带主机的地址按默认主机与端口补全。
func normalizeExposureAddr(addr, defaultHost, defaultPort string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return net.JoinHostPort(defaultHost, defaultPort)
	}
	if !strings.Contains(addr, ":") {
		// 纯端口（兼容旧调用），或裸主机名：按端口处理。
		if _, err := net.LookupPort("tcp", addr); err == nil || allDigits(addr) {
			return net.JoinHostPort(defaultHost, addr)
		}
		return net.JoinHostPort(addr, defaultPort)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// 无端口（如 IPv4 字面量 "127.0.0.1"）按默认端口补全。
		return net.JoinHostPort(addr, defaultPort)
	}
	if host == "" {
		host = defaultHost
	}
	if port == "" {
		port = defaultPort
	}
	return net.JoinHostPort(host, port)
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// listenAddrPublic 判断监听地址是否可能对公网可见：通配地址或非回环地址视为对外；
// 回环（127.0.0.0/8、::1）为本地监听，不公网可见。
func listenAddrPublic(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback()
	}
	// 主机名按对外处理（无法本地确认回环）。
	return true
}

// SeedExposures 写入暴露面清单（幂等 upsert）。
func (s *Service) SeedExposures(ctx context.Context, items []store.ExposureItem) error {
	for _, it := range items {
		if err := s.st.UpsertExposureItem(ctx, it); err != nil {
			return fmt.Errorf("auth: 写入暴露面 %s: %w", it.Service, err)
		}
	}
	return nil
}

// Exposures 列出暴露面清单。
func (s *Service) Exposures(ctx context.Context) ([]store.ExposureItem, error) {
	return s.st.ListExposureItems(ctx)
}
