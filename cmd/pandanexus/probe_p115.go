package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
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
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*doList && *pick == "" && *writeShare == "" && *writeUpload <= 0 {
		return errors.New("probe p115: 至少给 --ls / --pickcode / --write-share / --write-upload 之一")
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

	p := netdisk.NewP115()
	if *uaFlag == "-" {
		p.UA = ""
	} else if *uaFlag != "" {
		p.UA = *uaFlag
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
	if *writeShare != "" || *writeUpload > 0 {
		if err := runProbeP115Write(ctx, p, cookie, *writeShare, *writeUpload); err != nil {
			return err
		}
	}
	_ = os.Stdout
	return nil
}
