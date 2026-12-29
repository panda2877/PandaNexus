package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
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

// runProbeQuark 用已绑定（加密存库）的夸克 Cookie 实测接口（M-3）。
//
// 默认只读（--ls / --share / --download）；写操作必须显式给 --mkdir/--save/--delete。
// 输出里 URL 一律脱敏（probe.Mask）。
func runProbeQuark(args []string) error {
	fs := flag.NewFlagSet("probe quark", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	doList := fs.Bool("ls", false, "列目录")
	dir := fs.String("dir", "/", "列目录 / 删除 / 转存目标路径（绝对路径）")
	shareURL := fs.String("share", "", "夸克分享链接（取 token + 详情）")
	passcode := fs.String("passcode", "", "分享提取码（链接里带了可省）")
	doDownload := fs.String("download", "", "按 fid 取直链")
	doMkdir := fs.String("mkdir", "", "建目录（绝对路径）")
	doSave := fs.Bool("save", false, "配合 --share：把分享根目录文件转存到 --dir")
	doDelete := fs.String("delete", "", "删除路径（绝对路径）")
	raw := fs.Bool("raw", false, "打印直链原始 URL（仅调试）")
	fetch := fs.Bool("fetch", false, "配合 --download：用 Cookie+客户端 UA 对直链发 Range GET，验证 CDN 是否放行")
	noCookie := fs.Bool("fetch-no-cookie", false, "配合 --fetch：故意不带 Cookie 对比")
	e2e := fs.Bool("e2e", false, "适配器级端到端：QuarkAdapter.SaveShare → DownloadURL → Range 下载 → Delete 清理（配合 --share）")
	base := fs.String("base", "", "覆盖 API 基址（默认 drive-pc）")
	shareBase := fs.String("share-base", "", "覆盖分享 API 基址（默认 drive-h）")
	timeout := fs.Duration("timeout", 90*time.Second, "超时")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*doList && *shareURL == "" && *doDownload == "" && *doMkdir == "" && *doDelete == "" {
		return errors.New("probe quark: 至少给 --ls / --share / --download / --mkdir / --delete")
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
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	cookie, err := cred.GetCookie(ctx, "quark")
	if err != nil {
		return fmt.Errorf("读取夸克 Cookie 失败: %w", err)
	}
	if strings.TrimSpace(cookie) == "" {
		return errors.New("夸克 Cookie 为空：先在 /netdisk 绑定")
	}
	q := netdisk.NewQuark()
	if *base != "" {
		q.Base = *base
	}
	if *shareBase != "" {
		q.ShareBase = *shareBase
	}

	if *doList {
		fid, isDir, err := q.FindPath(ctx, cookie, *dir)
		if err != nil {
			return fmt.Errorf("解析路径 %s: %w", *dir, err)
		}
		if !isDir {
			return fmt.Errorf("%s 不是目录", *dir)
		}
		entries, err := q.ListDir(ctx, cookie, fid)
		if err != nil {
			return fmt.Errorf("列目录: %w", err)
		}
		fmt.Printf("dir=%s fid=%s 共 %d 项\n", *dir, fid, len(entries))
		for i, e := range entries {
			if i >= 50 {
				fmt.Printf("  ... 还有 %d 项\n", len(entries)-50)
				break
			}
			kind := "file"
			if e.IsDir {
				kind = "dir "
			}
			fmt.Printf("  [%s] fid=%s size=%d name=%s\n", kind, e.ID, e.Size, e.Name)
		}
	}

	if *shareURL != "" {
		pwdID, pwd, err := netdisk.QuarkShareID(*shareURL)
		if err != nil {
			return err
		}
		if *passcode != "" {
			pwd = *passcode
		}
		stoken, err := q.ShareToken(ctx, cookie, pwdID, pwd)
		if err != nil {
			return fmt.Errorf("分享令牌: %w", err)
		}
		fmt.Printf("分享 pwd_id=%s stoken=%s… (len=%d)\n", pwdID, stoken[:min(8, len(stoken))], len(stoken))
		files, err := q.ShareDetail(ctx, cookie, pwdID, stoken, "0")
		if err != nil {
			return fmt.Errorf("分享详情: %w", err)
		}
		fmt.Printf("分享根目录 %d 项\n", len(files))
		for i, f := range files {
			if i >= 20 {
				fmt.Printf("  ... 还有 %d 项\n", len(files)-20)
				break
			}
			kind := "file"
			if f.IsDir {
				kind = "dir "
			}
			fmt.Printf("  [%s] fid=%s size=%d name=%s token_len=%d\n", kind, f.FID, f.Size, f.Name, len(f.Token))
		}
		if *doSave {
			if len(files) == 0 {
				return errors.New("分享根目录为空，无可转存项")
			}
			toFID, err := q.EnsureDir(ctx, cookie, *dir)
			if err != nil {
				return fmt.Errorf("准备目标目录: %w", err)
			}
			fids := make([]string, 0, len(files))
			tokens := make([]string, 0, len(files))
			for _, f := range files {
				fids = append(fids, f.FID)
				tokens = append(tokens, f.Token)
			}
			taskID, err := q.SaveShare(ctx, cookie, pwdID, stoken, toFID, fids, tokens)
			if err != nil {
				return fmt.Errorf("发起转存: %w", err)
			}
			fmt.Printf("转存任务 task_id=%s，等待完成…\n", taskID)
			t, err := q.WaitTask(ctx, cookie, taskID, *timeout)
			if err != nil {
				return fmt.Errorf("转存任务: %w", err)
			}
			fmt.Printf("转存完成: status=%d finish=%v top_fids=%v\n", t.Status, t.Finish, t.TopFIDs)
		}
	}

	if *doDownload != "" {
		info, err := q.DownloadURL(ctx, cookie, *doDownload)
		if err != nil {
			return fmt.Errorf("取直链: %w", err)
		}
		fmt.Printf("取链成功: fid=%s file=%q size=%d\n", info.FID, info.FileName, info.Size)
		shape, _ := probe.Shape(info.DownloadURL)
		fmt.Printf("直链形态: host=%s path=%s params=%s expire_like=%v\n", shape.Host, shape.Path, shape.ParamSummary(), shape.ExpireLike)
		if *raw {
			fmt.Printf("直链原文: %s\n", info.DownloadURL)
		} else {
			fmt.Printf("直链(脱敏): %s\n", probe.Mask(info.DownloadURL))
		}
	}

	if *fetch && *doDownload != "" {
		info, err := q.DownloadURL(ctx, cookie, *doDownload)
		if err != nil {
			return fmt.Errorf("取直链: %w", err)
		}
		hdr := map[string]string{
			"User-Agent": netdisk.QuarkDefaultUA,
			"Referer":    "https://pan.quark.cn/",
		}
		if !*noCookie {
			hdr["Cookie"] = cookie
		}
		for _, rng := range []string{"bytes=0-1023", ""} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.DownloadURL, nil)
			if err != nil {
				return err
			}
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			if rng != "" {
				req.Header.Set("Range", rng)
			}
			resp, err := (&http.Client{Timeout: 40 * time.Second}).Do(req)
			if err != nil {
				return fmt.Errorf("CDN 请求(Range=%q): %w", rng, err)
			}
			buf := make([]byte, 256)
			n, _ := resp.Body.Read(buf)
			resp.Body.Close()
			fmt.Printf("fetch Range=%q status=%d content-range=%q ctype=%q bytes=%d head=%q\n",
				rng, resp.StatusCode, resp.Header.Get("Content-Range"), resp.Header.Get("Content-Type"), n, string(buf[:min(n, 80)]))
		}
	}

	if *e2e {
		if *shareURL == "" {
			return errors.New("--e2e 需要配合 --share")
		}
		ad := transfer.NewQuarkAdapter(cred, cfg.Transfer.QuarkTempDir)
		// 探测用独立子目录，清理只删它，不碰正在运行任务的中转文件。
		rel := fmt.Sprintf("probe-%d", time.Now().Unix())
		dir := path.Join(cfg.Transfer.QuarkTempDir, rel)
		files, err := ad.SaveShare(ctx, *shareURL, dir)
		if err != nil {
			return fmt.Errorf("适配器 SaveShare: %w", err)
		}
		fmt.Printf("[e2e] 1/4 转存完成: 展开 %d 个文件, 中转目录=%s\n", len(files), dir)
		if len(files) == 0 {
			return errors.New("[e2e] 分享内没有文件")
		}
		f := files[0]
		fmt.Printf("[e2e] 2/4 清单样例: path=%q size=%d (顶层项 %d 个)\n", f.Path, f.Size, len(files))
		link, err := ad.DownloadURL(ctx, path.Join(rel, strings.TrimLeft(f.Path, "/")))
		if err != nil {
			return fmt.Errorf("适配器 DownloadURL: %w", err)
		}
		shape, _ := probe.Shape(link.URL)
		fmt.Printf("[e2e] 3/4 取链成功: host=%s header_keys=%d\n", shape.Host, len(link.Headers))
		capN := int64(1024)
		if f.Size > 0 && f.Size < capN {
			capN = f.Size
		}
		data, err := transfer.NewHTTPDownloader(&http.Client{Timeout: 60 * time.Second})(
			ctx, link.URL, link.Headers, 0, capN)
		if err != nil {
			return fmt.Errorf("[e2e] 下载器取分片失败: %w", err)
		}
		fmt.Printf("[e2e]    下载器取到 %d 字节（期望 %d），前 4 字节=%q\n", len(data), capN, string(data[:min(4, len(data))]))
		if int64(len(data)) != capN {
			return fmt.Errorf("[e2e] 分片长度不符: got=%d want=%d", len(data), capN)
		}
		if err := ad.Delete(ctx, dir); err != nil {
			return fmt.Errorf("[e2e] 清理中转目录失败: %w", err)
		}
		fmt.Printf("[e2e] 4/4 清理完成（已删除本探测子目录 %s）\n", dir)
		return nil
	}

	if *doMkdir != "" {
		fid, err := q.EnsureDir(ctx, cookie, *doMkdir)
		if err != nil {
			return fmt.Errorf("建目录: %w", err)
		}
		fmt.Printf("目录就绪: %s fid=%s\n", *doMkdir, fid)
	}

	if *doDelete != "" {
		fid, isDir, err := q.FindPath(ctx, cookie, *doDelete)
		if err != nil {
			return fmt.Errorf("解析待删路径: %w", err)
		}
		if fid == "0" {
			return errors.New("拒绝删除根目录")
		}
		taskID, err := q.DeleteFiles(ctx, cookie, []string{fid})
		if err != nil {
			return fmt.Errorf("发起删除: %w", err)
		}
		fmt.Printf("删除已发起: path=%s fid=%s is_dir=%v task_id=%s\n", *doDelete, fid, isDir, taskID)
		if taskID != "" {
			t, err := q.WaitTask(ctx, cookie, taskID, *timeout)
			if err != nil {
				return fmt.Errorf("删除任务: %w", err)
			}
			fmt.Printf("删除完成: status=%d finish=%v\n", t.Status, t.Finish)
		}
	}
	return nil
}
