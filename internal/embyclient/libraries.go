package embyclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// virtualFoldersPath 是 Emby 媒体库列表 / 建库接口（Emby 4.10）。
//
// GET  列出全部媒体库（返回 [].Locations / CollectionType / LibraryOptions）
// POST 新建媒体库（**必须用 request body**，query 参数会被静默忽略）
const virtualFoldersPath = "/Library/VirtualFolders"

// VirtualFolder 是 GET /Library/VirtualFolders 返回的单个媒体库。
type VirtualFolder struct {
	Name           string         `json:"Name"`
	CollectionType string         `json:"CollectionType"`
	Locations      []string       `json:"Locations"`
	ItemId         string         `json:"ItemId"`
	Guid           string         `json:"Guid"`
	LibraryOptions map[string]any `json:"LibraryOptions"`
}

// CreateLibraryRequest 是 POST /Library/VirtualFolders 的 request body。
//
// 实测（Emby 4.10.3，见 docs/tech/br-05-library-playback.md §6.1）：
//   - 建库端点只认 request body，`?collectionType=...&paths=...` 会被静默忽略；
//   - body 里路径字段名是 Paths（GET 返回里叫 Locations）；
//   - CollectionType 取值 movies / tvshows；
//   - LibraryOptions 复制既有电影库并清空刮削/实时监视，守住 INV-1。
type CreateLibraryRequest struct {
	Name           string         `json:"Name"`
	CollectionType string         `json:"CollectionType"`
	RefreshLibrary bool           `json:"RefreshLibrary"`
	Paths          []string       `json:"Paths"`
	LibraryOptions map[string]any `json:"LibraryOptions,omitempty"`
}

// ListLibraries 读取 Emby 全部媒体库：GET {base}/Library/VirtualFolders。
//
// 鉴权用 X-Emby-Token 请求头，密钥不进 URL / 日志。
func (c *Client) ListLibraries(ctx context.Context) ([]VirtualFolder, error) {
	body, err := c.doJSON(ctx, http.MethodGet, virtualFoldersPath, nil)
	if err != nil {
		return nil, err
	}
	var folders []VirtualFolder
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(body, &folders); err != nil {
		return nil, fmt.Errorf("embyclient: 解析 %s 响应失败: %w", virtualFoldersPath, err)
	}
	return folders, nil
}

// CreateLibrary 新建媒体库：POST {base}/Library/VirtualFolders（request body）。
//
// 成功返回 2xx（Emby 通常回 204）。错误文本里的 API Key 会被打码。
func (c *Client) CreateLibrary(ctx context.Context, req CreateLibraryRequest) error {
	if strings.TrimSpace(req.Name) == "" {
		return fmt.Errorf("embyclient: 建库缺少 Name")
	}
	if strings.TrimSpace(req.CollectionType) == "" {
		return fmt.Errorf("embyclient: 建库缺少 CollectionType")
	}
	if len(req.Paths) == 0 {
		return fmt.Errorf("embyclient: 建库缺少 Paths")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("embyclient: 序列化建库请求失败: %w", err)
	}
	_, err = c.doJSON(ctx, http.MethodPost, virtualFoldersPath, payload)
	return err
}

// doJSON 发一个带 X-Emby-Token 的请求；非 2xx 返回打码后的错误。
func (c *Client) doJSON(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("embyclient: 客户端未初始化")
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("embyclient: 未配置 emby.base_url")
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("embyclient: 构造 %s 请求失败: %w", path, err)
	}
	if c.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.APIKey)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embyclient: 请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		if snippet := c.scrub(errBody); snippet != "" {
			return nil, fmt.Errorf("embyclient: %s 返回 HTTP %d: %s", path, resp.StatusCode, snippet)
		}
		return nil, fmt.Errorf("embyclient: %s 返回 HTTP %d", path, resp.StatusCode)
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("embyclient: 读取 %s 响应失败: %w", path, err)
	}
	return out, nil
}
