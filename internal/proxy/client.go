// Package proxy 封装 mihomo（Clash Meta）控制口，并提供「目标站可达性」探活与换节点自愈。
//
// 为什么不用节点级 delay：mihomo 只在顶层 /proxies 暴露内置与分组，provider 里的
// 订阅节点不在顶层，/proxies/{node}/delay 与 /providers/proxies/{p}/proxies/{node}/delay
// 都是 404（2026-12-30 在 xibei16g 的 mihomo v1.19.36 实测）。
// 而 PUT /proxies/{group} 可以把 URLTest/Fallback 组手动切到指定节点（实测 204 立即生效）。
//
// 因此本包的探活口径是：**切换到候选节点 → 经该出口真实请求目标站 → 判定能不能干活**。
// 这比「测延迟」更准：延迟好不等于目标站可达（被限流、被墙、节点只通部分站点都很常见）。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client 是 mihomo external-controller 的客户端。
type Client struct {
	BaseURL string
	Secret  string
	HTTP    *http.Client
}

// NewClient 构造控制口客户端；timeout<=0 时用 10s。
func NewClient(baseURL, secret string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Secret:  strings.TrimSpace(secret),
		HTTP:    &http.Client{Timeout: timeout},
	}
}

// ProxyInfo 是 /proxies 里的一个条目（组或内置）。
type ProxyInfo struct {
	Type    string   `json:"type"`
	Now     string   `json:"now"`
	All     []string `json:"all"`
	Alive   bool     `json:"alive"`
	UDP     bool     `json:"udp"`
	History []struct {
		Time  string `json:"time"`
		Delay int    `json:"delay"`
	} `json:"history"`
}

// Group 是可管理的节点组（Selector / URLTest / Fallback）。
type Group struct {
	Name string
	Info ProxyInfo
}

// Provider 是订阅 provider（节点池）。
type Provider struct {
	Name        string
	Type        string
	VehicleType string
	UpdatedAt   string
	NodeCount   int
}

// IsGroupType 判断类型是否是节点组。
func IsGroupType(t string) bool {
	switch t {
	case "Selector", "URLTest", "Fallback", "LoadBalance":
		return true
	}
	return false
}

// do 发一个控制口请求。
func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	if c.BaseURL == "" {
		return fmt.Errorf("proxy: 未配置 mihomo 控制口地址")
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return fmt.Errorf("proxy: 构造请求 %s 失败: %w", path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("proxy: 请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("proxy: %s 返回 HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 200))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("proxy: 解析 %s 失败: %w", path, err)
		}
	}
	return nil
}

// Version 返回 mihomo 版本号。
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
	}
	if err := c.do(ctx, http.MethodGet, "/version", nil, &out); err != nil {
		return "", err
	}
	return out.Version, nil
}

// Proxies 返回顶层 /proxies 全量（组 + DIRECT/REJECT 等内置）。
func (c *Client) Proxies(ctx context.Context) (map[string]ProxyInfo, error) {
	var out struct {
		Proxies map[string]ProxyInfo `json:"proxies"`
	}
	if err := c.do(ctx, http.MethodGet, "/proxies", nil, &out); err != nil {
		return nil, err
	}
	return out.Proxies, nil
}

// Groups 返回所有节点组。
func (c *Client) Groups(ctx context.Context) ([]Group, error) {
	all, err := c.Proxies(ctx)
	if err != nil {
		return nil, err
	}
	var out []Group
	for name, info := range all {
		if IsGroupType(info.Type) {
			out = append(out, Group{Name: name, Info: info})
		}
	}
	return out, nil
}

// Group 取一个组的详情（含 now 与全部成员）。
func (c *Client) Group(ctx context.Context, name string) (Group, error) {
	var info ProxyInfo
	if err := c.do(ctx, http.MethodGet, "/proxies/"+url.PathEscape(name), nil, &info); err != nil {
		return Group{}, err
	}
	return Group{Name: name, Info: info}, nil
}

// Switch 把组切到指定节点或子组（PUT /proxies/{group}）。
func (c *Client) Switch(ctx context.Context, group, node string) error {
	if strings.TrimSpace(group) == "" || strings.TrimSpace(node) == "" {
		return fmt.Errorf("proxy: 切换需要组名与节点名")
	}
	return c.do(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), map[string]string{"name": node}, nil)
}

// Providers 返回订阅 provider 列表。
func (c *Client) Providers(ctx context.Context) ([]Provider, error) {
	var out struct {
		Providers map[string]struct {
			Type        string `json:"type"`
			VehicleType string `json:"vehicleType"`
			UpdatedAt   string `json:"updatedAt"`
			Proxies     []any  `json:"proxies"`
		} `json:"providers"`
	}
	if err := c.do(ctx, http.MethodGet, "/providers/proxies", nil, &out); err != nil {
		return nil, err
	}
	var list []Provider
	for name, p := range out.Providers {
		list = append(list, Provider{
			Name: name, Type: p.Type, VehicleType: p.VehicleType,
			UpdatedAt: p.UpdatedAt, NodeCount: len(p.Proxies),
		})
	}
	return list, nil
}

// RefreshProvider 触发订阅更新（PUT /providers/proxies/{name}）。
func (c *Client) RefreshProvider(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("proxy: 刷新需要 provider 名")
	}
	return c.do(ctx, http.MethodPut, "/providers/proxies/"+url.PathEscape(name), nil, nil)
}

// Config 取运行配置片段（mode / mixed-port / allow-lan 等）。
func (c *Client) Config(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	if err := c.do(ctx, http.MethodGet, "/configs", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Rules 返回当前生效规则数（mihomo GET /rules；只取条数，不暴露规则内容里的订阅信息）。
func (c *Client) RulesCount(ctx context.Context) (int, error) {
	var out struct {
		Rules []struct {
			Type    string `json:"type"`
			Payload string `json:"payload"`
			Proxy   string `json:"proxy"`
		} `json:"rules"`
	}
	if err := c.do(ctx, http.MethodGet, "/rules", nil, &out); err != nil {
		return 0, err
	}
	return len(out.Rules), nil
}
