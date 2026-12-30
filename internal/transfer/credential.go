package transfer

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"pandanexus/internal/store"
)

// Keyring 保管本机密钥文件（BR-R5：凭据不落明文，AES-GCM 加密存储）。
type Keyring struct {
	path string
	key  []byte
}

// LoadOrCreateKeyring 读取或生成本机 32 字节密钥（0600）。
func LoadOrCreateKeyring(path string) (*Keyring, error) {
	if b, err := os.ReadFile(path); err == nil {
		if len(b) == 32 {
			return &Keyring{path: path, key: b}, nil
		}
		// 兼容 base64 文本形式
		if dec, derr := base64.StdEncoding.DecodeString(string(trimSpaceBytes(b))); derr == nil && len(dec) == 32 {
			return &Keyring{path: path, key: dec}, nil
		}
		return nil, fmt.Errorf("transfer: 密钥文件 %s 长度非法 (%d)", path, len(b))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return &Keyring{path: path, key: key}, nil
}

func trimSpaceBytes(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\n' || b[start] == '\r' || b[start] == '\t') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\n' || b[end-1] == '\r' || b[end-1] == '\t') {
		end--
	}
	return b[start:end]
}

// Encrypt 加密明文，返回 base64(ciphertext) 与 base64(nonce)。
func (k *Keyring) Encrypt(plain string) (cipherB64, nonceB64 string, err error) {
	block, err := aes.NewCipher(k.key)
	if err != nil {
		return "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", "", err
	}
	ct := gcm.Seal(nil, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(ct), base64.StdEncoding.EncodeToString(nonce), nil
}

// Decrypt 解密。
func (k *Keyring) Decrypt(cipherB64, nonceB64 string) (string, error) {
	ct, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return "", err
	}
	nonce, err := base64.StdEncoding.DecodeString(nonceB64)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(k.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// CredStore 是凭据的读写入口（加密后落 credential 表，BR-R5）。
type CredStore struct {
	kr *Keyring
	st *store.Store
}

// NewCredStore 构造凭据存储。
func NewCredStore(kr *Keyring, st *store.Store) *CredStore { return &CredStore{kr: kr, st: st} }

// SetCookie 加密保存 Cookie（按账号名，如 "p115" / "quark"）。
func (c *CredStore) SetCookie(ctx context.Context, name, cookie string) error {
	ct, nonce, err := c.kr.Encrypt(cookie)
	if err != nil {
		return err
	}
	return c.st.PutCredential(ctx, name, ct, nonce)
}

// GetCookie 读取并解密 Cookie。
func (c *CredStore) GetCookie(ctx context.Context, name string) (string, error) {
	row, err := c.st.GetCredential(ctx, name)
	if err != nil {
		return "", err
	}
	return c.kr.Decrypt(row.Ciphertext, row.Nonce)
}

// SetSecret 加密保存一段通用机密（不限于 Cookie）。
// 与 SetCookie 同一张表与同一套 AES-GCM，只是语义不同：例如 AstrBot Open API Key。
func (c *CredStore) SetSecret(ctx context.Context, name, secret string) error {
	return c.SetCookie(ctx, name, secret)
}

// GetSecret 读取并解密通用机密。
func (c *CredStore) GetSecret(ctx context.Context, name string) (string, error) {
	return c.GetCookie(ctx, name)
}

// Status 返回凭据状态（ok | auth_invalid | rate_limited）。
func (c *CredStore) Status(ctx context.Context, name string) (string, error) {
	row, err := c.st.GetCredential(ctx, name)
	if err != nil {
		return "", err
	}
	return row.Status, nil
}

// SetStatus 更新凭据状态。
func (c *CredStore) SetStatus(ctx context.Context, name, status string) error {
	return c.st.SetCredentialStatus(ctx, name, status)
}
