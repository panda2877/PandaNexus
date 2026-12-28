package transfer

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

// NewHTTPDownloader 返回按 Range 分片拉取直链的 Downloader（BR-2 §4：不整文件入内存）。
//
// 说明：
//   - 用 HTTP Range 请求 offset..offset+length-1；服务器不支持 Range 时（返回 200）
//     若 off > 0 则视为失败（无法续传），由上层按可重试失败处理；
//   - 未拿到完整 length 时按实际读取字节返回（短读即文件尾）。
func NewHTTPDownloader(client *http.Client) Downloader {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context, rawURL string, headers map[string]string, off, length int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("download: 构造请求: %w", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if off > 0 || length > 0 {
			if length > 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
			} else {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("download: 请求失败: %w", err)
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			if off > 0 {
				return nil, fmt.Errorf("download: 目标不支持 Range 续传（HTTP 200）")
			}
		case http.StatusPartialContent:
			// 正常分片响应
		case http.StatusRequestedRangeNotSatisfiable:
			return nil, nil // 已到文件尾
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return nil, fmt.Errorf("download: HTTP %d: %s", resp.StatusCode, string(body))
		}
		var r io.Reader = resp.Body
		if length > 0 {
			r = io.LimitReader(resp.Body, length)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, fmt.Errorf("download: 读取分片失败: %w", err)
		}
		return data, nil
	}
}
