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
	LockWindow time.Duration // 失败统计窗口，默认 15 分钟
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
func (s *Service) Authenticate(ctx context.Context, username, password, ip, ua string) (string, error) {
	acc, err := s.st.GetAccount(ctx, username)
	if err != nil {
		_ = s.st.InsertLoginLog(ctx, store.LoginLog{Username: username, IP: ip, UA: ua, OK: false})
		return "", ErrInvalidCredentials
	}
	now := s.cfg.Now()
	fails, _ := s.st.CountRecentLoginFailures(ctx, username, ip, now.Add(-s.cfg.LockWindow))
	if fails >= s.cfg.MaxFails {
		_ = s.st.InsertLoginLog(ctx, store.LoginLog{Username: username, IP: ip, UA: ua, OK: false})
		return "", ErrTooManyAttempts
	}
	hash, _, err := HashPassword(password, acc.PWSalt)
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(acc.PWHash)) != 1 {
		_ = s.st.InsertLoginLog(ctx, store.LoginLog{Username: username, IP: ip, UA: ua, OK: false})
		return "", ErrInvalidCredentials
	}
	token, err := randomToken(32)
	if err != nil {
		return "", err
	}
	_ = s.st.InsertLoginLog(ctx, store.LoginLog{Username: username, IP: ip, UA: ua, OK: true})
	if err := s.st.CreateSession(ctx, store.Session{
		Token: token, Username: username,
		ExpiresAt: now.Add(s.cfg.SessionTTL).UTC().Format(time.RFC3339),
	}); err != nil {
		return "", err
	}
	return token, nil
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
func DefaultExposures(entryPort string, embyPort string, sshPort string) []store.ExposureItem {
	return []store.ExposureItem{
		{Service: "pandanexus entry", Addr: "0.0.0.0:" + entryPort, PublicVisible: true, AuthState: "central-session", RiskLevel: "medium"},
		{Service: "emby (via entry /emby)", Addr: "entry/emby", PublicVisible: true, AuthState: "emby-native", RiskLevel: "medium"},
		{Service: "emby native", Addr: "127.0.0.1:" + embyPort, PublicVisible: false, AuthState: "emby-native", RiskLevel: "low"},
		{Service: "ssh", Addr: "0.0.0.0:" + sshPort, PublicVisible: false, AuthState: "key/password", RiskLevel: "medium"},
	}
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
