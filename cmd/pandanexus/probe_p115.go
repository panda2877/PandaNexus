package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/probe"
	"pandanexus/internal/store"
	"pandanexus/internal/transfer"
)

// runProbeP115 用已绑定（加密存库）的 115 Cookie 列目录 / 取直链 / 探测直链。
// 只读；输出 URL 一律脱敏（probe.Mask）。
func runProbeP115(args []string) error {
	fs := flag.NewFlagSet("probe p115", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	cid := fs.String("cid", "0", "列目录的目录 id")
	pick := fs.String("pickcode", "", "取直链的 pickcode")
	doList := fs.Bool("ls", false, "列目录")
	doProbe := fs.Bool("probe", false, "对取到的直链做 Range 探测")
	doRaw := fs.Bool("raw", false, "打印直链原始 URL（仅调试，会泄露凭据）")
	android := fs.Bool("android", false, "走 115 Android 接口取链（对比 UA 绑定）")
	web := fs.Bool("web", false, "走 115 网页版接口取链（≤200MB）")
	uaFlag := fs.String("ua", "", "覆盖取链 UA（验证 UA 绑定方向）")
	writeShare := fs.String("write-share", "", "写接口实测：先把该分享转存到探针目录（随后校验并清理）")
	writeUpload := fs.Int64("write-upload", 0, "写接口实测：上传指定字节数的随机测试文件（如 4194304），随后校验并清理")
	rmPath := fs.String("rm", "", "删除 115 指定绝对路径（文件或目录，进回收站）")
	upload4 := fs.Int64("upload4", 0, "4.0 分片/秒传路径实测：上传指定字节数的随机测试文件（如 10485760），随后校验并清理")
	shareLive := fs.Bool("share-live", false, "分享侧实测（M-2）：建探针目录/上传测试文件 → share/send 创建分享并打印链接（不自动清理）")
	shareSnap := fs.String("share-snap", "", "分享侧只读实测（M-2）：打印该分享的 share/snap 原始响应与解析结果（-cid 指定目录）")
	shareCancel := fs.String("share-cancel", "", "取消指定 share_code 的自建测试分享（share/updateshare action=cancel）")
	doSpace := fs.Bool("space", false, "配额实测（M-11）：调 115 空间配额接口并打印 total/used/free")
	rate := fs.Bool("rate", false, "限速/风控实测（M-4/V-4/V-6）：只读 1/2/4 req/s + 写入建目录/删除，触发风控即中止")
	rateBurst := fs.Bool("rate-burst", false, "配合 --rate：追加高频档（只读 8/16 req/s、零间隔连发×20、写 300/100ms）用于真机触发 V-6 风控响应（用户已同意）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*doList && !*doSpace && *pick == "" && *writeShare == "" && *writeUpload <= 0 && *upload4 <= 0 && *rmPath == "" && !*rate && !*shareLive && *shareSnap == "" && *shareCancel == "" {
		return errors.New("probe p115: 至少给 --ls / --pickcode / --write-share / --write-upload / --share-live / --share-snap / --rate 之一")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	kr, err := transfer.LoadOrCreateKeyring(filepath.Join(cfg.Data.Dir, "keyring"))
	if err != nil {
		return err
	}
	cred := transfer.NewCredStore(kr, st)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cookie, err := cred.GetCookie(ctx, "p115")
	if err != nil {
		return fmt.Errorf("读取 115 Cookie 失败: %w", err)
	}
	if upload4Flag := fs.Lookup("upload4"); (upload4Flag != nil && upload4Flag.Value.String() != "0") || *rate || *writeShare != "" || *shareLive || *shareCancel != "" {
		// 大文件分片上传、限速实测与分享侧写操作耗时可能超过 60s，不复用全局超时上下文。
		ctx, cancel = context.WithCancel(context.Background())
		defer cancel()
	}

	p := netdisk.NewP115()
	if *uaFlag == "-" {
		p.UA = ""
	} else if *uaFlag != "" {
		p.UA = *uaFlag
	}
	if *doSpace {
		info, err := p.Space(ctx, cookie)
		if err != nil {
			return fmt.Errorf("配额: %w", err)
		}
		fmt.Printf("配额: total=%d used=%d free=%d (%.2f GiB / %.2f GiB / %.2f GiB)\n",
			info.Total, info.Used, info.Free,
			float64(info.Total)/(1<<30), float64(info.Used)/(1<<30), float64(info.Free)/(1<<30))
	}
	if *doList {
		entries, err := p.ListDir(ctx, cookie, *cid)
		if err != nil {
			return fmt.Errorf("列目录: %w", err)
		}
		fmt.Printf("cid=%s 共 %d 项\n", *cid, len(entries))
		for i, e := range entries {
			if i >= 50 {
				fmt.Printf("  ... 还有 %d 项\n", len(entries)-50)
				break
			}
			kind := "file"
			if e.IsDir {
				kind = "dir "
			}
			fmt.Printf("  [%s] id=%s pc=%s size=%d name=%s\n", kind, e.ID, e.PickCode, e.Size, e.Name)
		}
	}
	if *pick != "" {
		var info *netdisk.DownloadInfo
		if *web {
			info, err = p.DownloadURLWeb(ctx, cookie, *pick)
		} else if *android {
			info, err = p.DownloadURLAndroid(ctx, cookie, *pick, "")
		} else {
			info, err = p.DownloadURL(ctx, cookie, *pick)
		}
		if err != nil {
			return fmt.Errorf("取直链: %w", err)
		}
		fmt.Printf("取链成功: file=%q size=%d pickcode=%s client=%d oss_id=%s\n",
			info.FileName, info.FileSize, info.PickCode, info.Client, info.OSSID)
		shape, _ := probe.Shape(info.URL)
		fmt.Printf("直链形态: host=%s path=%s params=%s expire_like=%v\n",
			shape.Host, shape.Path, shape.ParamSummary(), shape.ExpireLike)
		if *doRaw {
			fmt.Printf("直链原文: %s\n", info.URL)
		} else {
			fmt.Printf("直链(脱敏): %s\n", probe.Mask(info.URL))
		}
		if *doProbe {
			opts := probe.DefaultOptions()
			opts.UA = info.Header.Get("User-Agent")
			opts.Range = "bytes=0-1023"
			res := probe.ProbeURL(ctx, info.URL, opts)
			out, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(out))
		}
	}
	if *rmPath != "" {
		if err := rmP115Path(ctx, p, cookie, *rmPath); err != nil {
			return err
		}
	}
	if *upload4 > 0 {
		if err := runProbeP115Upload4(ctx, p, cookie, *upload4); err != nil {
			return err
		}
	}
	if *rate {
		if err := runProbeP115Rate(ctx, p, cookie, *rateBurst); err != nil {
			return err
		}
	}
	if *writeShare != "" || *writeUpload > 0 {
		if err := runProbeP115Write(ctx, p, cookie, *writeShare, *writeUpload); err != nil {
			return err
		}
	}
	if *shareLive {
		if err := runProbeP115ShareLive(ctx, p, cookie); err != nil {
			return err
		}
	}
	if *shareSnap != "" {
		if err := runProbeP115ShareSnap(ctx, p, cookie, *shareSnap, *cid); err != nil {
			return err
		}
	}
	if *shareCancel != "" {
		if err := runProbeP115ShareCancel(ctx, p, cookie, *shareCancel); err != nil {
			return err
		}
	}
	_ = os.Stdout
	return nil
}

// rmP115Path 删除 115 网盘上的指定绝对路径（文件或目录），逐级解析路径后调 rb/delete。
func rmP115Path(ctx context.Context, p *netdisk.P115, cookie, absPath string) error {
	clean := strings.Trim(path.Clean("/"+strings.TrimSpace(absPath)), "/")
	if clean == "" || clean == "." {
		return errors.New("rm: 拒绝删除 115 根目录")
	}
	dir, base := path.Dir("/"+clean), path.Base(clean)
	cid := "0"
	if dir != "/" && dir != "." {
		for _, name := range strings.Split(strings.Trim(dir, "/"), "/") {
			entries, err := p.ListDir(ctx, cookie, cid)
			if err != nil {
				return fmt.Errorf("rm: 列目录解析 %s 失败: %w", dir, err)
			}
			found := ""
			for _, e := range entries {
				if e.Name == name && e.IsDir {
					found = e.ID
					break
				}
			}
			if found == "" {
				return fmt.Errorf("rm: 目录不存在: %s", dir)
			}
			cid = found
		}
	}
	entries, err := p.ListDir(ctx, cookie, cid)
	if err != nil {
		return fmt.Errorf("rm: 列目录失败: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if e.Name == base {
			ids = append(ids, e.ID)
		}
	}
	if len(ids) == 0 {
		fmt.Printf("rm: %s 不存在（无需删除）\n", absPath)
		return nil
	}
	if err := p.DeleteFiles(ctx, cookie, cid, ids); err != nil {
		return fmt.Errorf("rm: 删除失败: %w", err)
	}
	fmt.Printf("rm: 已删除 %s（%d 项）\n", absPath, len(ids))
	return nil
}
