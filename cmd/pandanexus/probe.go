package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"pandanexus/internal/fakecdn"
	"pandanexus/internal/probe"
)

// runProbe 是 `pandanexus probe` 子命令入口（V-1 / M-6 只读探测）。
func runProbe(args []string) error {
	if len(args) == 0 {
		probeUsage()
		return errors.New("probe: 缺少子命令 url|strm|emby|serve|p115|quark")
	}
	switch args[0] {
	case "url":
		return probeURL(args[1:], false)
	case "strm":
		return probeURL(args[1:], true)
	case "emby":
		return probeEmby(args[1:])
	case "serve":
		return probeServe(args[1:])
	case "p115":
		return runProbeP115(args[1:])
	case "quark":
		return runProbeQuark(args[1:])
	case "rollback":
		return runProbeRollback(args[1:])
	default:
		probeUsage()
		return fmt.Errorf("probe: 未知子命令 %q", args[0])
	}
}

func probeUsage() {
	fmt.Fprint(os.Stderr, `用法:
  pandanexus probe url  --url URL [--ua S] [--cookie C] [--token T] [--range bytes=0-1023|none]
                        [--follow] [--timeout 15s] [--json]
  pandanexus probe strm --file FILE.strm [同上]
  pandanexus probe emby --base URL --item ID [--apikey K] [--play-url URL]
                        [--expect-file FILE.strm] [--ua S] [--timeout 15s] [--json]
  pandanexus probe serve --addr 127.0.0.1:8888 [--ttl 30m] [--require-ua S]
                         [--require-cookie S] [--secret S] [--no-range] [--id NAME]
  pandanexus probe p115 [--config F] --ls [--cid ID] | --pickcode PC [--probe]

说明:
  - 全部只读；输出中 URL 的 query 值一律脱敏为 <长度>，不落原值。
  - serve 起一个本地假 CDN，用于在没有 115 凭据时先验证工具与 Emby 链路。
`)
}

// probeFlags 收集 url / strm 共用的参数。
type probeFlags struct {
	urlStr  string
	file    string
	ua      string
	cookie  string
	token   string
	rng     string
	follow  bool
	timeout time.Duration
	asJSON  bool
}

func bindProbeFlags(fs *flag.FlagSet, pf *probeFlags) {
	fs.StringVar(&pf.urlStr, "url", "", "目标 URL")
	fs.StringVar(&pf.file, "file", "", "读取 .strm 文件作为目标 URL")
	fs.StringVar(&pf.ua, "ua", probe.DefaultOptions().UA, "请求 User-Agent")
	fs.StringVar(&pf.cookie, "cookie", "", "Cookie 头（默认不带）")
	fs.StringVar(&pf.token, "token", "", "Emby X-Emby-Token")
	fs.StringVar(&pf.rng, "range", probe.DefaultOptions().Range, "Range 头；none 表示不带")
	fs.BoolVar(&pf.follow, "follow", false, "跟随重定向（默认不跟随）")
	fs.DurationVar(&pf.timeout, "timeout", 15*time.Second, "单次请求超时")
	fs.BoolVar(&pf.asJSON, "json", false, "输出 JSON（默认人类可读）")
}

func (pf probeFlags) options() probe.Options {
	o := probe.DefaultOptions()
	o.UA = pf.ua
	o.Cookie = pf.cookie
	o.Token = pf.token
	o.Range = pf.rng
	o.Timeout = pf.timeout
	o.NoFollow = !pf.follow
	return o
}

// probeURL 处理 `probe url` 与 `probe strm`。
func probeURL(args []string, fromFile bool) error {
	pf := &probeFlags{}
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	bindProbeFlags(fs, pf)
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := strings.TrimSpace(pf.urlStr)
	if fromFile {
		raw, err := os.ReadFile(pf.file)
		if err != nil {
			return fmt.Errorf("probe: 读取 .strm 失败: %w", err)
		}
		target = strings.TrimSpace(string(raw))
		if i := strings.IndexByte(target, '\n'); i >= 0 {
			return errors.New("probe: .strm 不是单行（BR-5 §2 要求单行 URL）")
		}
	}
	if target == "" {
		return errors.New("probe: 缺少 --url 或 --file")
	}

	sh, err := probe.Shape(target)
	if err != nil {
		return err
	}
	res := probe.ProbeURL(context.Background(), target, pf.options())

	if pf.asJSON {
		return printJSON(map[string]any{"shape": sh, "result": res})
	}
	fmt.Printf("[probe] %s\n", probe.Mask(target))
	fmt.Printf("  host=%s path=%s\n", sh.Host, sh.Path)
	fmt.Printf("  参数: %s\n", sh.ParamSummary())
	if len(sh.ExpireLike) > 0 {
		fmt.Printf("  过期候选键（仅候选，不预设结论）: %s\n", strings.Join(sh.ExpireLike, ", "))
	} else {
		fmt.Printf("  过期候选键: （无命中）\n")
	}
	fmt.Printf("  请求: Range=%s UA=%q Cookie=%v\n", orNone(res.RequestedRange), pf.ua, pf.cookie != "")
	if res.Err != "" {
		fmt.Printf("  结果: %s\n", res.Verdict())
		return nil
	}
	fmt.Printf("  响应: %d  %dms\n", res.Status, res.ElapsedMS)
	fmt.Printf("    Content-Type=%s  Accept-Ranges=%s  Content-Range=%s  Content-Length=%d\n",
		orNone(res.ContentType), orNone(res.AcceptRanges), orNone(res.ContentRange), res.ContentLength)
	if res.LocationMasked != "" {
		fmt.Printf("    Location=%s\n", res.LocationMasked)
	}
	if res.BodyPrefix != "" && !res.Playable() {
		fmt.Printf("    body前缀: %s\n", res.BodyPrefix)
	}
	fmt.Printf("  判定: %s\n", res.Verdict())
	return nil
}

// probeEmby 处理 `probe emby`（V-1 判定）。
func probeEmby(args []string) error {
	fs := flag.NewFlagSet("probe emby", flag.ContinueOnError)
	var (
		base       = fs.String("base", "", "Emby 根地址，如 http://192.168.1.180:8096")
		item       = fs.String("item", "", "Emby 条目 ID")
		apikey     = fs.String("apikey", "", "Emby API Key（也可用 --token）")
		playURL    = fs.String("play-url", "", "直接指定播放请求地址（覆盖 --base/--item）")
		expectFile = fs.String("expect-file", "", ".strm 文件，用于比对 Location")
		ua         = fs.String("ua", probe.DefaultOptions().UA, "请求 User-Agent")
		rng        = fs.String("range", probe.DefaultOptions().Range, "跟随后的 Range 头")
		timeout    = fs.Duration("timeout", 15*time.Second, "单次请求超时")
		asJSON     = fs.Bool("json", false, "输出 JSON")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	u := strings.TrimSpace(*playURL)
	if u == "" {
		if *base == "" || *item == "" {
			return errors.New("probe emby: 需要 --play-url，或 --base + --item")
		}
		u = probe.BuildEmbyStreamURL(*base, *item, *apikey)
	}
	expected := ""
	if *expectFile != "" {
		raw, err := os.ReadFile(*expectFile)
		if err != nil {
			return fmt.Errorf("probe emby: 读取 .strm 失败: %w", err)
		}
		expected = strings.TrimSpace(string(raw))
	}
	opts := probe.DefaultOptions()
	opts.UA = *ua
	opts.Range = *rng
	opts.Timeout = *timeout
	opts.Token = *apikey
	chk := probe.CheckEmby(context.Background(), u, expected, opts)

	if *asJSON {
		return printJSON(chk)
	}
	fmt.Printf("[emby] 请求 %s\n", chk.PlayURLMasked)
	fmt.Printf("  首个响应: %d  %dms\n", chk.First.Status, chk.First.ElapsedMS)
	if chk.LocationMasked != "" {
		fmt.Printf("  Location: %s\n", chk.LocationMasked)
	}
	fmt.Printf("  Location 与 .strm 一致: %s\n", yesNo(chk.LocationMatch, chk.ExpectedMasked == ""))
	fmt.Printf("  Location 指回 Emby 自身（经中转）: %s\n", map[bool]string{true: "是 ✗", false: "否 ✓"}[chk.LocationOnEmby])
	if chk.Followed != nil {
		fmt.Printf("  跟随后拉流: %s（%d，%s，%dms）\n", chk.Followed.Verdict(), chk.Followed.Status,
			orNone(chk.Followed.ContentType), chk.Followed.ElapsedMS)
	}
	for _, n := range chk.Notes {
		fmt.Printf("  备注: %s\n", n)
	}
	fmt.Printf("  V-1 结论: %s\n", map[bool]string{true: "通过", false: "未通过"}[chk.Passed])
	return nil
}

// probeServe 起一个本地假 CDN，便于无 115 凭据时先跑通链路。
func probeServe(args []string) error {
	fs := flag.NewFlagSet("probe serve", flag.ContinueOnError)
	var (
		addr     = fs.String("addr", "127.0.0.1:8888", "监听地址")
		ttl      = fs.Duration("ttl", 0, "链接有效期（>0 时链接带 t= 且过期返 403）")
		secret   = fs.String("secret", "pandanexus-demo", "签名密钥（TTL>0 时启用 sign）")
		reqUA    = fs.String("require-ua", "", "要求 UA 含该串，否则 403")
		reqCk    = fs.String("require-cookie", "", "要求 Cookie 含该串，否则 403")
		noRange  = fs.Bool("no-range", false, "忽略 Range，总是 200（用于验证拖动依赖）")
		itemID   = fs.String("id", "demo123", "示例文件 id")
		asJSON   = fs.Bool("json", false, "以 JSON 输出启动信息")
		emitStrm = fs.String("emit-strm", "", "把示例直链写成 .strm 文件（原值只入文件不进日志）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := fakecdn.Config{
		TTL:           *ttl,
		Sign:          *ttl > 0,
		Secret:        *secret,
		RequireUA:     *reqUA,
		RequireCookie: *reqCk,
		NoRange:       *noRange,
	}

	base := "http://" + *addr
	sample := cfg.URL(base, *itemID)
	if *emitStrm != "" {
		if err := os.WriteFile(*emitStrm, []byte(sample+"\n"), 0o644); err != nil {
			return fmt.Errorf("probe serve: 写 .strm 失败: %w", err)
		}
	}
	if *asJSON {
		_ = printJSON(map[string]any{"addr": *addr, "sample_url_masked": probe.Mask(sample), "ttl": ttl.String()})
	} else {
		fmt.Printf("[serve] 假 CDN 监听 %s\n", *addr)
		fmt.Printf("  示例直链（脱敏）: %s\n", probe.Mask(sample))
		if *emitStrm != "" {
			fmt.Printf("  已写入 .strm: %s（内含真实直链，勿入库/勿上传）\n", *emitStrm)
		}
		if *ttl > 0 {
			fmt.Printf("  有效期: %s（过期后返 403，可验证 M-6 分支 B / 失效可见）\n", *ttl)
		}
		if *noRange {
			fmt.Printf("  Range: 已禁用（总是 200，可验证 V-1 对 206 的依赖）\n")
		}
	}
	srv := &http.Server{Addr: *addr, Handler: fakecdn.Handler(cfg), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = io.WriteString(os.Stdout, string(b)+"\n")
	return err
}

func yesNo(ok, skipped bool) string {
	if skipped {
		return "（未提供 .strm，跳过比对）"
	}
	if ok {
		return "一致 ✓"
	}
	return "不一致 ✗"
}

func orNone(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
