package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/netdisk"
)

// probeP115WebBase 是 115 webapi base（与 internal/netdisk/p115_files.go 一致）。
const probeP115WebBase = "https://webapi.115.com"

// p115ProbeHeaders 给探针里的分享侧写操作（share/send、share/updateshare）设置请求头。
// 与 netdisk.setShareHeaders 保持一致；不打印 cookie。
func p115ProbeHeaders(req *http.Request, cookie, ua string) {
	if ua == "" {
		ua = netdisk.DefaultUA
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", "https://115.com")
}

// p115ProbePostForm 发送表单 POST 并返回原始响应体（错误信息不含 cookie）。
func p115ProbePostForm(ctx context.Context, p *netdisk.P115, cookie, endpoint string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", probeP115WebBase+endpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	p115ProbeHeaders(req, cookie, p.UA)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return body, fmt.Errorf("%s HTTP %d", endpoint, resp.StatusCode)
	}
	return body, nil
}

// rawJSONString 从 RawMessage 或 any 里取字符串值（数字也转字符串）。
func rawJSONString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	}
	return ""
}

func indentJSON(raw []byte) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return strings.TrimSpace(string(raw))
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(out)
}

// runProbeP115ShareLive 是 115 分享侧（M-2）真机实测的前半段：
//
//  1. 建探针目录 /pandanexus-probe-share-<ts>（及子目录 sub）；
//  2. 上传两个随机小文件（probe-a.bin 在根、probe-b.bin 在 sub）；
//  3. POST /share/send 分享「probe-a.bin + sub 目录」；
//  4. 打印 share/send 原始响应与分享链接，**不自动清理**（后续用 --share-snap / --write-share
//     验证，再用 --share-cancel 取消分享、--rm 删除探针目录）。
func runProbeP115ShareLive(ctx context.Context, p *netdisk.P115, cookie string) error {
	ts := time.Now().Format("20060102-150405")
	rootDir := "/pandanexus-probe-share-" + ts
	cid, err := p.EnsureDir(ctx, cookie, rootDir)
	if err != nil {
		return fmt.Errorf("share-live: 建探针目录失败: %w", err)
	}
	fmt.Printf("probe_dir=%s cid=%s\n", rootDir, cid)

	subCID, err := p.Mkdir(ctx, cookie, cid, "sub")
	if err != nil {
		return fmt.Errorf("share-live: 建子目录失败: %w", err)
	}
	fmt.Printf("sub_cid=%s\n", subCID)

	upload := func(targetCID, name string, size int) (*netdisk.UploadResult, error) {
		data := make([]byte, size)
		if _, err := rand.Read(data); err != nil {
			return nil, err
		}
		return p.UploadFile(ctx, cookie, targetCID, name, bytes.NewReader(data), int64(size))
	}
	aRes, err := upload(cid, "probe-a.bin", 2048)
	if err != nil {
		return fmt.Errorf("share-live: 上传 probe-a.bin 失败: %w", err)
	}
	bRes, err := upload(subCID, "probe-b.bin", 1024)
	if err != nil {
		return fmt.Errorf("share-live: 上传 probe-b.bin 失败: %w", err)
	}
	fmt.Printf("file_a: fid=%s pick=%s size=%d\n", aRes.FileID, aRes.PickCode, aRes.Size)
	fmt.Printf("file_b: fid=%s pick=%s size=%d\n", bRes.FileID, bRes.PickCode, bRes.Size)

	// 分享根下「一个文件 + 一个目录」：验证 share/snap 根层与子目录两种条目。
	fileIDs := aRes.FileID + "," + subCID
	body, err := p115ProbePostForm(ctx, p, cookie, "/share/send", url.Values{
		"file_ids":    {fileIDs},
		"is_asc":      {"1"},
		"order":       {"file_name"},
		"ignore_warn": {"1"},
	})
	if err != nil {
		return fmt.Errorf("share-live: share/send 失败: %w (body=%s)", err, indentJSON(body))
	}
	fmt.Printf("share/send file_ids=%s\n", fileIDs)
	fmt.Printf("share/send raw:\n%s\n", indentJSON(body))

	var env struct {
		State bool            `json:"state"`
		Error string          `json:"error"`
		Errno json.RawMessage `json:"errno"`
		Code  json.RawMessage `json:"code"`
		Msg   string          `json:"msg"`
		Data  map[string]any  `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return fmt.Errorf("share-live: share/send 响应解析失败: %w", err)
	}
	shareCode := rawJSONString(env.Data["share_code"])
	receiveCode := rawJSONString(env.Data["receive_code"])
	if shareCode == "" {
		return fmt.Errorf("share-live: share/send 未返回 share_code（state=%v error=%q errno=%s code=%s msg=%q）",
			env.State, env.Error, string(env.Errno), string(env.Code), env.Msg)
	}
	shareURL := "https://115.com/s/" + shareCode
	if receiveCode != "" {
		shareURL += "?password=" + receiveCode
	}
	fmt.Printf("share_code=%s receive_code=%s share_url=%s\n", shareCode, receiveCode, shareURL)
	fmt.Printf("cleanup_hint: probe p115 --config /opt/pandanexus/config.yaml --share-cancel %s ; probe p115 --config /opt/pandanexus/config.yaml --rm %s\n",
		shareCode, rootDir)
	return nil
}

// runProbeP115ShareSnap 是只读实测：直接 GET /share/snap 打印原始响应，再用 netdisk.ShareSnap
// 打印解析结果（便于比对字段差异）。cid 复用 -cid（默认 "0" 根目录）。
func runProbeP115ShareSnap(ctx context.Context, p *netdisk.P115, cookie, shareURL, cid string) error {
	link, err := netdisk.ParseP115Share(shareURL)
	if err != nil {
		return fmt.Errorf("share-snap: 解析链接失败: %w", err)
	}
	if cid == "" {
		cid = "0"
	}
	q := url.Values{
		"share_code":   {link.ShareCode},
		"receive_code": {link.ReceiveCode},
		"cid":          {cid},
		"offset":       {"0"},
		"limit":        {"110"},
		"format":       {"json"},
	}
	req, err := http.NewRequestWithContext(ctx, "GET", probeP115WebBase+"/share/snap?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	p115ProbeHeaders(req, cookie, p.UA)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("share-snap: 请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	fmt.Printf("share/snap HTTP %d cid=%s share_code=%s receive_code=%q\n",
		resp.StatusCode, cid, link.ShareCode, link.ReceiveCode)
	fmt.Printf("share/snap raw:\n%s\n", indentJSON(raw))

	entries, err := p.ShareSnap(ctx, cookie, link, cid, 0, 0)
	if err != nil {
		return fmt.Errorf("share-snap: ShareSnap 解析失败: %w", err)
	}
	fmt.Printf("ShareSnap parsed %d entries:\n", len(entries))
	out, _ := json.MarshalIndent(entries, "", "  ")
	fmt.Println(string(out))
	return nil
}

// runProbeP115ShareCancel 取消一个自建测试分享（POST /share/updateshare action=cancel）。
func runProbeP115ShareCancel(ctx context.Context, p *netdisk.P115, cookie, shareCode string) error {
	shareCode = strings.TrimSpace(shareCode)
	if shareCode == "" {
		return errors.New("share-cancel: share_code 为空")
	}
	body, err := p115ProbePostForm(ctx, p, cookie, "/share/updateshare", url.Values{
		"share_code": {shareCode},
		"action":     {"cancel"},
	})
	if err != nil {
		return fmt.Errorf("share-cancel: %w (body=%s)", err, indentJSON(body))
	}
	fmt.Printf("share/updateshare action=cancel share_code=%s raw:\n%s\n", shareCode, indentJSON(body))
	return nil
}
