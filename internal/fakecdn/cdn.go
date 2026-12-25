// Package fakecdn 提供一个本地的「假 115 CDN」HTTP 处理器。
//
// 用途：在没有 115 凭据 / 没接真账号的前提下，先验证探测工具本身与
// Emby 对 .strm 的处理链路（Range 206、过期 403、UA/Cookie 绑定）。
// 它不是业务代码，只服务于 V-1 / M-6 的本地与服务器演练。
package fakecdn

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Config 描述假 CDN 的行为。
type Config struct {
	Payload       []byte        // 响应体内容，默认生成 4MiB 可辨识数据
	TTL           time.Duration // >0：要求 URL 带 t=<unix>，过期返 403
	Sign          bool          // 要求 sign=<hmac16>
	Secret        string        // 签名密钥
	RequireUA     string        // 非空：UA 不含该串则 403
	RequireCookie string        // 非空：必须带该 Cookie 片段
	NoRange       bool          // true：忽略 Range，总是 200（用于验证 V-1 的拖动依赖）
	Now           func() time.Time
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Config) payload() []byte {
	if len(c.Payload) > 0 {
		return c.Payload
	}
	b := make([]byte, 4*1024*1024)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// Sign 计算签名：hmac-sha256(secret, id+"|"+t) 的 hex 前 16 位。
func (c Config) sign(id string, t int64) string {
	m := hmac.New(sha256.New, []byte(c.Secret))
	fmt.Fprintf(m, "%s|%d", id, t)
	return hex.EncodeToString(m.Sum(nil))[:16]
}

// URL 生成一条符合当前 Config 规则的可播放链接。
func (c Config) URL(base, id string) string {
	base = strings.TrimRight(base, "/")
	u := fmt.Sprintf("%s/f/%s", base, id)
	var q []string
	if c.TTL > 0 {
		t := c.now().Add(c.TTL).Unix()
		q = append(q, "t="+strconv.FormatInt(t, 10))
		if c.Sign {
			q = append(q, "sign="+c.sign(id, t))
		}
	}
	if len(q) > 0 {
		u += "?" + strings.Join(q, "&")
	}
	return u
}

// Handler 返回假 CDN 的 http.Handler。
func Handler(cfg Config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/f/") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/f/")
		if id == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if cfg.RequireUA != "" && !strings.Contains(r.UserAgent(), cfg.RequireUA) {
			http.Error(w, "ua rejected", http.StatusForbidden)
			return
		}
		if cfg.RequireCookie != "" && !strings.Contains(r.Header.Get("Cookie"), cfg.RequireCookie) {
			http.Error(w, "cookie rejected", http.StatusForbidden)
			return
		}
		if cfg.TTL > 0 {
			ts := r.URL.Query().Get("t")
			if ts == "" {
				http.Error(w, "missing t", http.StatusForbidden)
				return
			}
			t, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				http.Error(w, "bad t", http.StatusForbidden)
				return
			}
			if cfg.now().Unix() > t {
				http.Error(w, "link expired", http.StatusForbidden)
				return
			}
			if cfg.Sign && r.URL.Query().Get("sign") != cfg.sign(id, t) {
				http.Error(w, "bad sign", http.StatusForbidden)
				return
			}
		}

		body := cfg.payload()
		w.Header().Set("Content-Type", "video/mp4")
		if cfg.NoRange {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")

		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
			return
		}
		start, end, ok := parseRange(rng, int64(len(body)))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		part := body[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(part)))
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, strings.NewReader(string(part)))
		}
	})
}

// parseRange 解析单段 Range 头：bytes=start-end / bytes=start-。
func parseRange(h string, size int64) (int64, int64, bool) {
	h = strings.TrimSpace(h)
	if !strings.HasPrefix(h, "bytes=") || strings.Contains(h, ",") {
		return 0, 0, false
	}
	h = strings.TrimPrefix(h, "bytes=")
	a, b, found := strings.Cut(h, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if bs := strings.TrimSpace(b); bs != "" {
		e, err := strconv.ParseInt(bs, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		if e < start {
			return 0, 0, false
		}
		if e < size {
			end = e
		}
	}
	return start, end, true
}
