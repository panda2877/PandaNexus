package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"pandanexus/internal/netdisk"
)

// runProbeP115Write 是 115 写接口的串行实测（M-2 / V-4 / V-6）：
//
//  1. mkdir 探针目录（/pandanexus-probe/<ts>）
//  2. 分享详情（只读）
//  3. 分享转存（写：share/receive）
//  4. 核对目标目录内容（只读）
//  5. 上传测试文件（写：分片上传，4MB）
//  6. 核对上传结果（只读：列目录 + 大小）
//  7. 清理：先删目录内全部内容（写：rb/delete），再删探针目录
//
// 每步打印耗时。任何一步失败都会停下并**尝试清理已创建的内容**（清理失败只打印，不覆盖主错误）。
func runProbeP115Write(ctx context.Context, p *netdisk.P115, cookie, shareURL string, uploadBytes int64) error {
	ts := time.Now().Format("20060102-150405")
	probeDir := "/pandanexus-probe-" + ts
	step := func(msg string, t0 time.Time) {
		fmt.Printf("[%s] %s\n", time.Since(t0).Round(time.Millisecond), msg)
	}

	var cleanupFns []func()
	defer func() {
		for i := len(cleanupFns) - 1; i >= 0; i-- {
			cleanupFns[i]()
		}
	}()
	cleanup := func(what string, fn func()) {
		cleanupFns = append(cleanupFns, func() {
			t0 := time.Now()
			fn()
			step("cleanup "+what, t0)
		})
	}

	// 1) mkdir 探针目录
	t0 := time.Now()
	cid, err := p.EnsureDir(ctx, cookie, probeDir)
	if err != nil {
		return fmt.Errorf("1) 新建探针目录失败: %w", err)
	}
	step(fmt.Sprintf("1) mkdir %s → cid=%s", probeDir, cid), t0)

	cleanup("删除探针目录 "+probeDir, func() {
		if err := p.DeleteFiles(ctx, cookie, "0", []string{cid}); err != nil {
			fmt.Printf("  cleanup 失败（探针目录 %s cid=%s）: %v\n", probeDir, cid, err)
			return
		}
		fmt.Printf("  探针目录已删: %s\n", probeDir)
	})

	// 2) 分享详情（只读）
	if strings.TrimSpace(shareURL) != "" {
		t0 = time.Now()
		link, err := netdisk.ParseP115Share(shareURL)
		if err != nil {
			return fmt.Errorf("2) 解析分享链接失败: %w", err)
		}
		root, err := p.ShareListAll(ctx, cookie, link, "0")
		if err != nil {
			return fmt.Errorf("2) 分享详情失败: %w", err)
		}
		step(fmt.Sprintf("2) 分享详情: share_code=%s receive_code=%q 根层 %d 项", link.ShareCode, link.ReceiveCode, len(root)), t0)
		for i, e := range root {
			if i >= 10 {
				fmt.Printf("   ... 还有 %d 项\n", len(root)-10)
				break
			}
			kind := "file"
			if e.IsDir {
				kind = "dir "
			}
			fmt.Printf("   [%s] id=%s size=%d name=%s\n", kind, e.ID, e.Size, e.Name)
		}

		// 3) 分享转存（写）
		for _, e := range root {
			if strings.TrimSpace(e.ID) == "" {
				continue
			}
			t0 = time.Now()
			if err := p.ShareReceive(ctx, cookie, link, e.ID, cid); err != nil {
				return fmt.Errorf("3) 转存 %q(id=%s) 失败: %w", e.Name, e.ID, err)
			}
			step(fmt.Sprintf("3) 转存 %q → %s", e.Name, probeDir), t0)
		}
		// 4) 核对
		t0 = time.Now()
		got, err := p.ListDir(ctx, cookie, cid)
		if err != nil {
			return fmt.Errorf("4) 转存后列目录失败: %w", err)
		}
		step(fmt.Sprintf("4) 转存后目标目录 %d 项", len(got)), t0)
		for i, e := range got {
			if i >= 10 {
				fmt.Printf("   ... 还有 %d 项\n", len(got)-10)
				break
			}
			kind := "file"
			if e.IsDir {
				kind = "dir "
			}
			fmt.Printf("   [%s] id=%s size=%d name=%s\n", kind, e.ID, e.Size, e.Name)
		}
		// 清理转存进来的项（写）
		if len(got) > 0 {
			ids := make([]string, 0, len(got))
			for _, e := range got {
				if e.ID != "" {
					ids = append(ids, e.ID)
				}
			}
			t0 = time.Now()
			if err := p.DeleteFiles(ctx, cookie, cid, ids); err != nil {
				fmt.Printf("  转存项清理失败: %v\n", err)
			} else {
				step(fmt.Sprintf("4b) 删除转存进入的 %d 项", len(ids)), t0)
			}
		}
	}

	// 5) 上传测试文件（写）
	if uploadBytes > 0 {
		data := make([]byte, uploadBytes)
		if _, err := rand.Read(data); err != nil {
			return fmt.Errorf("5) 生成测试数据失败: %w", err)
		}
		t0 = time.Now()
		res, err := p.UploadFile(ctx, cookie, cid, "probe-upload.bin", bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return fmt.Errorf("5) 上传测试文件失败: %w", err)
		}
		step(fmt.Sprintf("5) 上传 %d 字节 → %s/probe-upload.bin（file_id=%s pick_code=%s）", uploadBytes, probeDir, res.FileID, res.PickCode), t0)
		// 6) 核对
		t0 = time.Now()
		got, err := p.ListDir(ctx, cookie, cid)
		if err != nil {
			return fmt.Errorf("6) 上传后列目录失败: %w", err)
		}
		found := false
		for _, e := range got {
			if e.Name == "probe-upload.bin" {
				found = true
				step(fmt.Sprintf("6) 核对: 存在 size=%d（期望 %d）", e.Size, uploadBytes), t0)
				if e.Size != uploadBytes {
					return fmt.Errorf("6) 上传大小不符: got=%d want=%d", e.Size, uploadBytes)
				}
			}
		}
		if !found {
			return errors.New("6) 上传后目标目录里找不到 probe-upload.bin")
		}
	}
	return nil
}

// runProbeP115Upload4 是 115 正式上传协议（4.0 秒传预检 + OSS 分片）的串行实测：
// 建探针目录 → 生成随机文件落盘 → UploadFileMultipart（>8MiB 时会是多片）→ 核对目录大小 → 清理。
func runProbeP115Upload4(ctx context.Context, p *netdisk.P115, cookie string, bytes int64) error {
	if bytes <= 0 {
		return errors.New("upload4: 字节数必须 > 0")
	}
	ts := time.Now().Format("20060102-150405")
	probeDir := "/pandanexus-probe4-" + ts
	t0 := time.Now()
	cid, err := p.EnsureDir(ctx, cookie, probeDir)
	if err != nil {
		return fmt.Errorf("upload4: 建探针目录失败: %w", err)
	}
	fmt.Printf("[%s] mkdir %s → cid=%s\n", time.Since(t0).Round(time.Millisecond), probeDir, cid)
	defer func() {
		if err := p.DeleteFiles(context.Background(), cookie, "0", []string{cid}); err != nil {
			fmt.Printf("cleanup 失败（探针目录 %s）: %v\n", probeDir, err)
			return
		}
		fmt.Printf("cleanup: 已删探针目录 %s\n", probeDir)
	}()

	// /tmp 是 tmpfs（内存盘），大文件放持久盘，免得 no space left on device。
	tmp := "/opt/pandanexus/tmp/p115-upload4-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".bin"
	if err := os.MkdirAll(filepath.Dir(tmp), 0o750); err != nil {
		return fmt.Errorf("upload4: 建临时目录失败: %w", err)
	}
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("upload4: 创建临时文件失败: %w", err)
	}
	defer os.Remove(tmp)
	buf := make([]byte, 1<<20)
	var written int64
	for written < bytes {
		n := int64(len(buf))
		if written+n > bytes {
			n = bytes - written
		}
		if _, err := rand.Read(buf[:n]); err != nil {
			f.Close()
			return err
		}
		if _, err := f.Write(buf[:n]); err != nil {
			f.Close()
			return err
		}
		written += n
	}
	if err := f.Close(); err != nil {
		return err
	}
	src, err := netdisk.OpenFileSource(tmp)
	if err != nil {
		return err
	}
	defer src.Close()
	name := fmt.Sprintf("probe4-%d.bin", bytes)
	t0 = time.Now()
	parts := int((bytes + (8 << 20) - 1) / (8 << 20))
	last := 0
	res, err := p.UploadFileMultipart(ctx, cookie, cid, name, src, netdisk.UploadMultipartOptions{
		OnProgress: func(done, total int) {
			if done > last {
				last = done
				fmt.Printf("  [%s] 分片 %d/%d 完成\n", time.Since(t0).Round(time.Millisecond), done, total)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("upload4: 上传失败: %w", err)
	}
	fmt.Printf("[%s] upload4 完成 name=%s size=%d（预计分片数 %d）pick_code=%s sha1=%s\n",
		time.Since(t0).Round(time.Millisecond), name, bytes, parts, res.PickCode, res.SHA1)
	t0 = time.Now()
	entries, err := p.ListDir(ctx, cookie, cid)
	if err != nil {
		return fmt.Errorf("upload4: 列目录失败: %w", err)
	}
	found := false
	for _, e := range entries {
		if e.Name == name {
			found = true
			if e.Size != bytes {
				return fmt.Errorf("upload4: 大小校验不通过（远端 %d，期望 %d）", e.Size, bytes)
			}
		}
	}
	if !found {
		return fmt.Errorf("upload4: 远端未见文件 %s", name)
	}
	fmt.Printf("[%s] 核对通过：列表可见且大小一致\n", time.Since(t0).Round(time.Millisecond))
	return nil
}
