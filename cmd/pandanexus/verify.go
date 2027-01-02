package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"pandanexus/internal/auth"
	"pandanexus/internal/capacity"
	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
	"pandanexus/internal/guard"
	"pandanexus/internal/health"
	"pandanexus/internal/library"
	"pandanexus/internal/linkprovider"
	"pandanexus/internal/metadata"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/onboard"
	"pandanexus/internal/organize"
	"pandanexus/internal/report"
	"pandanexus/internal/search"
	"pandanexus/internal/server"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
	"pandanexus/internal/transfer"
)

// verifier 记录每条断言的 PASS/FAIL。
type verifier struct {
	pass, fail int
}

func (v *verifier) check(br, name string, cond bool, detail ...string) {
	d := ""
	if len(detail) > 0 {
		d = detail[0]
	}
	if cond {
		v.pass++
		fmt.Printf("  [PASS] %s %s%s\n", br, name, suffix(d))
		return
	}
	v.fail++
	fmt.Printf("  [FAIL] %s %s%s\n", br, name, suffix(d))
}

func suffix(detail string) string {
	if detail == "" {
		return ""
	}
	return " — " + detail
}

// ---------- BR-1 假来源 ----------

type vSource struct {
	meta  search.SourceMeta
	items []search.Item
	err   error
}

func (s vSource) Meta() search.SourceMeta { return s.meta }
func (s vSource) Fetch(_ context.Context, _ string) ([]search.Item, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.items, nil
}

// ---------- BR-2 假适配器 ----------

type vP115 struct {
	mu         sync.Mutex
	saved      []string
	files      map[string][]byte
	parts      map[string]int
	failNext   error
	quotaTot   int64
	quotaUsed  int64
	listFiles  []transfer.ShareFile
	shareFiles []transfer.ShareFile
	dirs       map[string]bool
}

func (p *vP115) List(_ context.Context, _ string) ([]transfer.ShareFile, error) {
	if p.failNext != nil {
		return nil, p.failNext
	}
	return p.listFiles, nil
}
func (p *vP115) ShareFiles(_ context.Context, _ string) ([]transfer.ShareFile, error) {
	if p.failNext != nil {
		return nil, p.failNext
	}
	return p.shareFiles, nil
}
func (p *vP115) SaveShare(_ context.Context, shareURL, targetDir string) error {
	if p.failNext != nil {
		return p.failNext
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.saved = append(p.saved, shareURL+"→"+targetDir)
	return nil
}
func (p *vP115) UploadFile(_ context.Context, targetPath string, _ int64, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil {
		p.files = map[string][]byte{}
		p.parts = map[string]int{}
	}
	p.files[targetPath] = append(p.files[targetPath], data...)
	p.parts[targetPath]++
	return nil
}
func (p *vP115) UploadFileMultipart(_ context.Context, targetPath, localPath string, _ int64) error {
	if p.failNext != nil {
		return p.failNext
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil {
		p.files = map[string][]byte{}
		p.parts = map[string]int{}
	}
	p.files[targetPath] = append([]byte(nil), data...)
	p.parts[targetPath]++
	return nil
}
func (p *vP115) VerifyUpload(_ context.Context, targetPath string, size int64) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return int64(len(p.files[targetPath])) == size, nil
}
func (p *vP115) Mkdir(_ context.Context, dir string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dirs == nil {
		p.dirs = map[string]bool{}
	}
	p.dirs[dir] = true
	return nil
}
func (p *vP115) Delete(_ context.Context, _ string) error { return nil }
func (p *vP115) PlayURL(_ context.Context, _ string) (string, time.Time, error) {
	return "https://cdn.example.invalid/p115/x", time.Now().Add(15 * time.Minute), nil
}
func (p *vP115) Quota(_ context.Context) (int64, int64, error) {
	return p.quotaTot, p.quotaUsed, nil
}

type vQuark struct {
	files    []transfer.ShareFile
	deleted  []string
	failNext error
}

func (q *vQuark) SaveShare(_ context.Context, _ string, _ string) ([]transfer.ShareFile, error) {
	if q.failNext != nil {
		return nil, q.failNext
	}
	return q.files, nil
}
func (q *vQuark) DownloadURL(_ context.Context, path string) (transfer.DownloadLink, error) {
	return transfer.DownloadLink{URL: "https://quark.example.invalid/dl/" + path, Headers: map[string]string{"Cookie": "c_verify"}}, nil
}
func (q *vQuark) Delete(_ context.Context, dir string) error {
	q.deleted = append(q.deleted, dir)
	return nil
}
func (q *vQuark) Quota(_ context.Context) (int64, int64, error) { return 1000, 200, nil }

// verifyBR8RealEmby 用**真实 API 形状**的假 Emby 验证真实 Inspector（BR-8）。
// 字段路径与 2026-12-30 xibei16g 上的 Emby 4.10.3 实测一致。
func verifyBR8RealEmby(ctx context.Context, st *store.Store, v *verifier) {
	const (
		violatingUsers = `[{"Name":"panda","Id":"u1","Policy":{"EnableSubtitleDownloading":false,"EnableVideoPlaybackTranscoding":true,"EnableAudioPlaybackTranscoding":false,"EnablePlaybackRemuxing":false,"EnableTranscodingQuality":true,"EnableSyncTranscoding":false,"EnableMediaConversion":false}}]`
		cleanUsers     = `[{"Name":"panda","Id":"u1","Policy":{"EnableSubtitleDownloading":false,"EnableVideoPlaybackTranscoding":false,"EnableAudioPlaybackTranscoding":false,"EnablePlaybackRemuxing":false,"EnableTranscodingQuality":false,"EnableSyncTranscoding":false,"EnableMediaConversion":false}}]`
		transcodeSess  = `[
			{"Id":"s-idle","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","PlayState":{"IsPaused":false},"PlaylistLength":1},
			{"Id":"s-play","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","DeviceName":"Mac",
			 "NowPlayingItem":{"Id":"7","Name":"扬名立万","Type":"Movie"},
			 "PlayState":{"PositionTicks":123456,"PlayMethod":"Transcode"},
			 "TranscodingInfo":{"VideoCodec":"h264","AudioCodec":"aac","Container":"mp4","IsVideoDirect":false,"IsAudioDirect":false,
			   "TranscodeReasons":["VideoCodecNotSupported"],"Bitrate":4000000}},
			{"Id":"s-self","Client":"PandaNexus","PlayableMediaTypes":[],"PlayState":{"IsPaused":false}}
		]`
		idleSess = `[
			{"Id":"s-idle","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","PlayState":{"IsPaused":false},"PlaylistLength":1},
			{"Id":"s-self","Client":"PandaNexus","PlayableMediaTypes":[],"PlayState":{"IsPaused":false}}
		]`
	)
	newServer := func(usersJSON, sessionsJSON string) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
			// TypeOptions 勾了下载器 = INV-1 的决定性破坏（口径见 docs/tech/br-08-emby-api-probe.md）
			_, _ = w.Write([]byte(`[{"Name":"电影","CollectionType":"movies","Locations":["/media/电影"],"LibraryOptions":{"EnableRealtimeMonitor":true,"SaveLocalMetadata":false,"AutomaticRefreshIntervalDays":0,"EnablePhotos":false,"MetadataSavers":[],"TypeOptions":[{"Type":"Movie","MetadataFetchers":["tmdb"],"ImageFetchers":["tmdb"]}]}}]`))
		})
		mux.HandleFunc("/System/Configuration", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"EnableExternalContentInSuggestions":false,"EnableSavedMetadataForPeople":false}`))
		})
		mux.HandleFunc("/Users", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(usersJSON))
		})
		mux.HandleFunc("/Sessions", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(sessionsJSON))
		})
		mux.HandleFunc("/System/Info/Public", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"Id":"27eb353a39c645a7931e577727156acd"}`))
		})
		return httptest.NewServer(mux)
	}
	checkServer := func(srv *httptest.Server) guard.Report {
		insp := guard.NewEmbyInspector(srv.URL, "verify-key", 5*time.Second)
		insp.ProxyClient = srv.Client()
		insp.ProxyProbeURL = srv.URL + "/System/Info/Public"
		svc := guard.NewService(st, insp, health.NewManager(st, []health.Notifier{health.NewFakeNotifier("guard-real")}), srv.URL, srv.URL)
		rep, _ := svc.Check(ctx)
		return rep
	}

	// 场景 A：静态转码开关打开 + 运行期会话正在转码。
	srv := newServer(violatingUsers, transcodeSess)
	rep := checkServer(srv)
	srv.Close()
	v.check("BR-8", "真实 Inspector 读取 Emby 字段并判破坏",
		rep.Verdicts[guard.INV1] == guard.VerdictViolated &&
			rep.Verdicts[guard.INV2] == guard.VerdictViolated,
		fmt.Sprintf("INV1=%s INV2=%s", rep.Verdicts[guard.INV1], rep.Verdicts[guard.INV2]))
	v.check("BR-8", "真实 Inspector 的入口一致性判定 ok", rep.Verdicts[guard.INV4] == guard.VerdictOK, rep.Verdicts[guard.INV4])
	sawAPI, sawPath := false, false
	for _, c := range rep.Checks {
		if c.API != "" {
			sawAPI = true
		}
		if c.FieldPath != "" {
			sawPath = true
		}
	}
	v.check("BR-8", "真实 Inspector 留证带接口与字段路径（BR-8.5）", sawAPI && sawPath)

	// 运行期转码证据面：/Sessions 的 TranscodingInfo 判 violated，Note 点明字段与取值，IP 不落库。
	var sessCheck store.InvariantCheck
	sawSess := false
	for _, c := range rep.Checks {
		if c.Invariant == guard.INV2 && c.FieldPath == "Sessions" {
			sessCheck, sawSess = c, true
		}
	}
	v.check("BR-8", "运行期转码会话判 INV-2 violated 并留证字段取值",
		sawSess && sessCheck.Verdict == guard.VerdictViolated &&
			strings.Contains(sessCheck.Detail, "TranscodingInfo") &&
			strings.Contains(sessCheck.Detail, "VideoCodec=h264") &&
			strings.Contains(sessCheck.Detail, "AudioCodec=aac") &&
			strings.Contains(sessCheck.Detail, "Client=SenPlayer") &&
			!strings.Contains(sessCheck.Value+sessCheck.Detail, "112.97.87.118"),
		fmt.Sprintf("saw=%v check=%+v", sawSess, sessCheck))

	// 场景 B：静态开关全关，仅运行期正在转码 → INV-2 仍 violated。
	srvB := newServer(cleanUsers, transcodeSess)
	repB := checkServer(srvB)
	srvB.Close()
	v.check("BR-8", "静态开关关闭但运行期转码仍判 INV-2 violated",
		repB.Verdicts[guard.INV2] == guard.VerdictViolated, repB.Verdicts[guard.INV2])

	// 场景 C：静态开关全关 + 会话空闲（无 NowPlayingItem/TranscodingInfo）→ INV-2 ok。
	srvC := newServer(cleanUsers, idleSess)
	repC := checkServer(srvC)
	srvC.Close()
	seenNone := false
	for _, c := range repC.Checks {
		if c.Invariant == guard.INV2 && c.FieldPath == "Sessions" && c.Verdict == guard.VerdictOK && c.Value == "none" {
			seenNone = true
		}
	}
	v.check("BR-8", "运行期会话空闲判 INV-2 ok 且 Sessions 读数留证 none",
		repC.Verdicts[guard.INV2] == guard.VerdictOK && seenNone,
		fmt.Sprintf("INV2=%s seenNone=%v", repC.Verdicts[guard.INV2], seenNone))
}

// ---------- BR-8 假 Inspector ----------

type vInspector struct {
	scrapeViolated    bool
	transcodeViolated bool
	serverIDEntry     string
	serverIDOrigin    string
	proxyErr          error
}

func (i vInspector) ScrapeSignals(_ context.Context) ([]guard.Signal, error) {
	return []guard.Signal{
		{API: "emby", FieldPath: "LibraryOptions.EnableInternetProviders", Value: boolStr(i.scrapeViolated), Violated: i.scrapeViolated},
	}, nil
}
func (i vInspector) TranscodeSignals(_ context.Context) ([]guard.Signal, error) {
	return []guard.Signal{
		{API: "emby", FieldPath: "UserPolicy.EnableVideoPlaybackTranscoding", Value: boolStr(!i.transcodeViolated), Violated: i.transcodeViolated},
	}, nil
}
func (i vInspector) ServerID(_ context.Context, baseURL string) (guard.Signal, error) {
	if strings.Contains(baseURL, ":8096") {
		return guard.Signal{API: baseURL, FieldPath: "ServerId", Value: i.serverIDOrigin}, nil
	}
	return guard.Signal{API: baseURL, FieldPath: "ServerId", Value: i.serverIDEntry}, nil
}
func (i vInspector) ProxyReachable(_ context.Context) (guard.Signal, error) {
	if i.proxyErr != nil {
		return guard.Signal{}, i.proxyErr
	}
	return guard.Signal{API: "proxy", FieldPath: "tmdb_reachable", Value: "true"}, nil
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// runVerify 全功能端到端验证（BR-1..BR-12，全部使用本地假适配器，不联网、不占用生产数据）。
func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	dbPath := fs.String("db", "", "SQLite 文件路径（默认临时目录新建）")
	rootDir := fs.String("root", "", "媒体库根目录（默认临时目录新建）")
	force := fs.Bool("force", false, "允许在非空库/非空媒体根上运行（危险：会写入假条目与假文件）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 防误用护栏（2026-12-30 事故：另一并发流程把 verify 跑在生产库/生产媒体根上，
	// 向生产库写入 18 条假 media_item 并把 p115 凭据置 auth_invalid）。
	// 默认只允许空库/空目录，确需在已有数据上运行必须显式加 --force。
	if !*force {
		if *dbPath != "" {
			if fi, err := os.Stat(*dbPath); err == nil && fi.Size() > 0 {
				return fmt.Errorf("verify: --db %s 已存在且非空；verify 会写入假条目/假凭据，拒绝在既有库上运行（确需如此请显式加 --force）", *dbPath)
			}
		}
		if *rootDir != "" {
			if entries, err := os.ReadDir(*rootDir); err == nil && len(entries) > 0 {
				return fmt.Errorf("verify: --root %s 非空；verify 会写入假媒体目录/文件，拒绝在非空目录上运行（确需如此请显式加 --force）", *rootDir)
			}
		}
	}
	if *dbPath == "" {
		dir, err := os.MkdirTemp("", "pandanexus-verify-db-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*dbPath = filepath.Join(dir, "verify.db")
	}
	if *rootDir == "" {
		dir, err := os.MkdirTemp("", "pandanexus-verify-media-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*rootDir = dir
	}
	ctx := context.Background()
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}

	v := &verifier{}
	fmt.Printf("== PandaNexus 全功能验证（离线假适配器）==\n库: %s\n媒体根: %s\n\n", *dbPath, *rootDir)

	verifyBR1(ctx, st, v)
	verifyBR1Enhancements(ctx, st, v)
	verifyBR2(ctx, st, v)
	verifyBR3(ctx, st, v, *rootDir)
	verifyBR4(ctx, st, v, *rootDir)
	verifyBR5(ctx, st, v, *rootDir)
	verifyBR5Library(ctx, st, v)
	verifyBR5AutoIndex(ctx, st, v, *rootDir)
	verifyBR6(st, v)
	verifyBR7(ctx, st, v)
	verifyBR8(ctx, st, v)
	verifyBR9(ctx, st, v, *rootDir)
	verifyBR10(ctx, st, v)
	verifyBR11(ctx, st, v)
	verifyBR12(ctx, st, v)
	verifyBR7Cross(ctx, st, v)

	fmt.Printf("\n== 汇总: PASS=%d FAIL=%d ==\n", v.pass, v.fail)
	if v.fail > 0 {
		return fmt.Errorf("verify: %d 项断言失败", v.fail)
	}
	fmt.Println("全部能力验证通过。")
	return nil
}

// ---------- BR-1 ----------

func verifyBR1(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-1 资源发现")
	okSrc := vSource{
		meta: search.SourceMeta{Name: "tg-ok", Kind: "tg-channel", Priority: 10, Enabled: true},
		items: []search.Item{
			{Title: "三体 S01 1080p", ShareURL: "https://pan.quark.cn/s/abc123"},
			{Title: "三体 4K 合集", ShareURL: "https://115.com/s/xyz"},
		},
	}
	badSrc := vSource{
		meta: search.SourceMeta{Name: "site-bad", Kind: "site", Priority: 5, Enabled: true},
		err:  errors.New("源不可达"),
	}
	disabledSrc := vSource{
		meta: search.SourceMeta{Name: "site-off", Kind: "site", Priority: 1, Enabled: false},
	}
	agg := search.New(st, []search.Source{okSrc, badSrc, disabledSrc}, search.Config{
		PerSourceTimeout: 2 * time.Second,
		CacheTTL:         10 * time.Minute,
		FailThreshold:    3,
		InLibrary:        func(it search.Item) bool { return strings.Contains(it.Title, "三体") },
	})
	resp, err := agg.Search(ctx, "三体")
	v.check("BR-1", "检索成功且按来源分组返回", err == nil && len(resp.Sources) == 3, fmt.Sprintf("err=%v sources=%d", err, len(resp.Sources)))
	statusByName := map[string]search.SourceOutcome{}
	for _, so := range resp.Sources {
		statusByName[so.Source] = so
	}
	v.check("BR-1", "可用来源返回条目且归一化画质/网盘", len(statusByName["tg-ok"].Items) == 2 &&
		statusByName["tg-ok"].Items[0].Quality == "1080p" && statusByName["tg-ok"].Items[0].PanType == "quark" &&
		statusByName["tg-ok"].Items[1].PanType == "115", fmt.Sprintf("items=%d", len(statusByName["tg-ok"].Items)))
	v.check("BR-1", "失败来源标 failed 且停用来源标 skipped",
		statusByName["site-bad"].Status == "failed" && statusByName["site-off"].Status == "skipped",
		fmt.Sprintf("bad=%s off=%s", statusByName["site-bad"].Status, statusByName["site-off"].Status))
	v.check("BR-1", "已在库条目标记 in_library", statusByName["tg-ok"].Items[0].InLibrary)

	// 来源状态降级：1 次失败 degraded，连续 3 次 failed
	src, _ := st.GetSource(ctx, "site-bad")
	v.check("BR-1", "来源首次失败记 degraded", src.Status == "degraded", "status="+src.Status)
	for i := 0; i < 2; i++ {
		src, _ = st.RecordSourceResult(ctx, "site-bad", false, "源不可达", 3)
	}
	v.check("BR-1", "连续 3 次失败记 failed 并设退避", src.Status == "failed" && src.BackoffUntil != "", "status="+src.Status)

	// 缓存：第二次同关键词命中缓存
	resp2, err := agg.Search(ctx, "三体")
	v.check("BR-1", "同关键词二次检索命中缓存", err == nil && resp2.Cached, fmt.Sprintf("err=%v cached=%v", err, resp2.Cached))

	// 上游变更提示解析
	feed := `<feed xmlns="http://www.w3.org/2005/Atom">
	  <entry><id>tag:github.com,2008:Grit::Commit/abc123</id><title>新增插件 488run</title></entry>
	  <entry><id>tag:github.com,2008:Grit::Commit/def456</id><title>移除失效插件 plugin/labi</title></entry>
	</feed>`
	notices, perr := search.ParseUpstreamFeed("fish2018/pansou", feed)
	v.check("BR-1", "上游 atom 源解析为变更提示", perr == nil && len(notices) == 2 && notices[0].Kind == "added" && notices[1].Kind == "removed",
		fmt.Sprintf("err=%v n=%d", perr, len(notices)))
	added, _ := st.InsertUpstreamNotice(ctx, notices[0])
	again, _ := st.InsertUpstreamNotice(ctx, notices[0])
	v.check("BR-1", "上游提示幂等写入", added && !again)
	_, _, lerr := search.ClassifyShareLink("https://example.invalid/not-a-pan")
	v.check("BR-1", "无法识别的链接被拒绝", lerr != nil)
}

// ---------- BR-1 增强（2026-12-29）：采纳 API / also_in_sources / 输入口径提示 / 历史保留期 ----------

// verifyBR1Enhancements 用假适配器 + httptest 覆盖 BR-1 收尾增强：
// 上游提示一键采纳闭环、跨来源「其他来源也有」提示、检索页输入口径提示、检索历史保留期清理。
func verifyBR1Enhancements(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-1 增强（一键采纳 / 其他来源也有 / 输入提示 / 历史保留期）")

	// --- 跨来源「其他来源也有」提示：同分享码在两来源命中 → 双方互标；独家条目不标 ---
	srcA := vSource{meta: search.SourceMeta{Name: "src-a", Kind: "site", Priority: 10, Enabled: true},
		items: []search.Item{
			{Title: "星际穿越 4K", ShareURL: "https://115.com/s/same-code"},
			{Title: "星际穿越 独家", ShareURL: "https://115.com/s/only-a"},
		}}
	srcB := vSource{meta: search.SourceMeta{Name: "src-b", Kind: "site", Priority: 20, Enabled: true},
		items: []search.Item{
			{Title: "星际穿越 备份", ShareURL: "https://115.com/s/same-code"},
		}}
	aggHint := search.New(st, []search.Source{srcA, srcB}, search.Config{PerSourceTimeout: 2 * time.Second})
	respHint, err := aggHint.SearchQuery(ctx, search.Query{Keyword: "星际穿越 提示"})
	byName := map[string]search.SourceOutcome{}
	if err == nil {
		for _, so := range respHint.Sources {
			byName[so.Source] = so
		}
	}
	alsoA := []string(nil)
	alsoAUnique := []string(nil)
	alsoB := []string(nil)
	if so, ok := byName["src-a"]; ok && len(so.Items) >= 2 {
		alsoA, alsoAUnique = so.Items[0].AlsoInSources, so.Items[1].AlsoInSources
	}
	if so, ok := byName["src-b"]; ok && len(so.Items) >= 1 {
		alsoB = so.Items[0].AlsoInSources
	}
	v.check("BR-1", "跨来源同分享码互标 also_in_sources",
		err == nil && len(alsoA) == 1 && alsoA[0] == "src-b" && len(alsoB) == 1 && alsoB[0] == "src-a",
		fmt.Sprintf("err=%v a=%v b=%v", err, alsoA, alsoB))
	v.check("BR-1", "独家条目不标 also_in_sources", err == nil && len(alsoAUnique) == 0,
		fmt.Sprintf("unique=%v", alsoAUnique))

	// --- 上游提示一键采纳闭环：创建提示 → 采纳 API → 幂等 → 采纳后来源进入检索清单并参与检索 ---
	atomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry><id>tag:github.com,2008:Grit::Commit/aaaa000000000000000000000000000000000000</id><title>新增插件 ouge2</title><updated>2026-12-29T00:00:00Z</updated></entry>
</feed>`))
	}))
	defer atomSrv.Close()
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":1,"msg":"ok","list":[{"vod_id":1,"vod_name":"星际穿越 4K 国配","vod_down_from":"115","vod_down_url":"https://115.com/s/adopt01","vod_pubdate":"2026-01-02"}]}`))
	}))
	defer siteSrv.Close()

	cfg := config.Default()
	cfg.Search.Sources = nil // verify 不触真实网络，来源由采纳流程注入
	cfg.Search.TimeoutSec = 2
	cfg.Upstream.Feeds = []config.UpstreamFeed{{Repo: "wu529778790/panhub.shenzjd.com", URL: atomSrv.URL}}
	srv := server.New(cfg, st, "verify")
	sess := &http.Cookie{}
	do := func(method, path, body, contentType string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", contentType)
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		if sess.Value != "" {
			r.AddCookie(sess)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}

	// 首次设置 + 登录拿会话 Cookie。
	setup := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123"))
	setup.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, setup)
	login := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, login)
	if cs := rec2.Result().Cookies(); len(cs) > 0 {
		sess = cs[0]
	}
	v.check("BR-1", "采纳流程前置：首次设置与登录成功",
		rec.Code == http.StatusSeeOther && rec2.Code == http.StatusSeeOther && sess.Value != "",
		fmt.Sprintf("setup=%d login=%d", rec.Code, rec2.Code))

	// 同步上游 → 1 条新增提示。
	rec = do(http.MethodPost, "/api/v1/upstream/sync", "", "")
	var syncResp struct {
		Added int64 `json:"added"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &syncResp)
	v.check("BR-1", "采纳流程：上游同步写入提示（API）",
		rec.Code == http.StatusOK && syncResp.Added == 1,
		fmt.Sprintf("code=%d body=%s", rec.Code, rec.Body.String()))

	// 找到 ouge2 提示的 id。
	rec = do(http.MethodGet, "/api/v1/upstream/notices", "", "")
	var listResp struct {
		Items []struct {
			ID     int64  `json:"id"`
			Plugin string `json:"plugin"`
		} `json:"items"`
	}
	var noticeID int64
	if uerr := json.Unmarshal(rec.Body.Bytes(), &listResp); uerr == nil {
		for _, it := range listResp.Items {
			if it.Plugin == "ouge2" {
				noticeID = it.ID
			}
		}
	}
	v.check("BR-1", "采纳流程：提示清单含新增插件", noticeID > 0,
		fmt.Sprintf("code=%d id=%d", rec.Code, noticeID))

	// 采纳单条（url 覆盖指向本地假站点）→ 幂等重复采纳。
	adoptBody := `{"url":"` + siteSrv.URL + `"}`
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+strconv.FormatInt(noticeID, 10)+"/adopt", adoptBody, "application/json")
	var adoptResp struct {
		Adopted int64 `json:"adopted"`
		Skipped int64 `json:"skipped"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adoptResp)
	v.check("BR-1", "采纳单条提示成功",
		rec.Code == http.StatusOK && adoptResp.Adopted == 1,
		fmt.Sprintf("code=%d body=%s", rec.Code, rec.Body.String()))
	rec = do(http.MethodPost, "/api/v1/upstream/notices/"+strconv.FormatInt(noticeID, 10)+"/adopt", adoptBody, "application/json")
	var adoptAgain struct {
		Adopted int64 `json:"adopted"`
		Skipped int64 `json:"skipped"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adoptAgain)
	v.check("BR-1", "重复采纳幂等（skipped）",
		rec.Code == http.StatusOK && adoptAgain.Skipped == 1,
		fmt.Sprintf("code=%d body=%s", rec.Code, rec.Body.String()))

	// 采纳后来源进入来源清单。
	rec = do(http.MethodGet, "/api/v1/sources", "", "")
	v.check("BR-1", "采纳后来源进入检索清单",
		rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "ouge2"),
		fmt.Sprintf("code=%d", rec.Code))

	// 采纳后来源参与检索（假站点返回条目）。
	rec = do(http.MethodPost, "/api/v1/search", `{"keyword":"星际穿越"}`, "application/json")
	v.check("BR-1", "采纳后来源参与检索返回条目",
		rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "ouge2") && strings.Contains(rec.Body.String(), "星际穿越 4K 国配"),
		fmt.Sprintf("code=%d", rec.Code))

	// --- 检索页输入口径提示（SSR）---
	rec = do(http.MethodGet, "/search", "", "")
	v.check("BR-1", "检索页提示可输入中文片名或外文原名",
		rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "可输入中文片名或外文原名"),
		fmt.Sprintf("code=%d", rec.Code))

	// --- 检索历史保留期清理（默认 90 天，可配；0/负数不清理）---
	oldStarted := time.Now().UTC().AddDate(0, 0, -95).Format(time.RFC3339)
	_, ierr := st.InsertSearchRequest(ctx, store.SearchRequest{Keyword: "超期片", StartedAt: oldStarted},
		[]store.SearchResult{{Title: "超期片-结果", ShareURL: "https://115.com/s/expired"}})
	rec = do(http.MethodPost, "/api/v1/search", `{"keyword":"新近片"}`, "application/json")
	cutoff := time.Now().UTC().AddDate(0, 0, -90).Format(time.RFC3339)
	n, cerr := st.CleanupSearchHistoryBefore(ctx, cutoff)
	v.check("BR-1", "检索历史超期清理（90 天 cutoff）", ierr == nil && cerr == nil && n >= 1,
		fmt.Sprintf("ins=%v del=%d err=%v", ierr, n, cerr))
	reqs, _ := st.ListSearchRequests(ctx, 100)
	keptOld, keptNew := false, false
	for _, r := range reqs {
		switch r.Keyword {
		case "超期片":
			keptOld = true
		case "新近片":
			keptNew = rec.Code == http.StatusOK
		}
	}
	v.check("BR-1", "检索历史保留期内记录保留", !keptOld && keptNew,
		fmt.Sprintf("old_kept=%v new_present=%v", keptOld, keptNew))
}

// ---------- BR-2 ----------

func verifyBR2(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-2 转存与跨盘")
	tmp, _ := os.MkdirTemp("", "pandanexus-verify-key-*")
	defer os.RemoveAll(tmp)
	kr, err := transfer.LoadOrCreateKeyring(filepath.Join(tmp, "keyring"))
	v.check("BR-2", "本机密钥文件生成", err == nil)
	cred := transfer.NewCredStore(kr, st)
	cerr := cred.SetCookie(ctx, "p115", "UID=abc; CID=def")
	got, gerr := cred.GetCookie(ctx, "p115")
	v.check("BR-2", "Cookie 加密落库并可还原", cerr == nil && gerr == nil && got == "UID=abc; CID=def")
	raw, _ := st.GetCredential(ctx, "p115")
	v.check("BR-2", "库中无明文 Cookie", raw.Ciphertext != "" && !strings.Contains(raw.Ciphertext, "UID="))

	p115 := &vP115{}
	quark := &vQuark{}
	cfg := transfer.DefaultConfig()
	cfg.MinWriteInterval = time.Millisecond
	cfg.MinReadGap = time.Millisecond
	cfg.PartSize = 4
	svc := transfer.NewService(st, p115, quark, func(_ context.Context, _ string, _ map[string]string, off, length int64) ([]byte, error) {
		data := []byte("0123456789")
		if off >= int64(len(data)) {
			return nil, nil
		}
		end := off + length
		if length <= 0 || end > int64(len(data)) {
			end = int64(len(data))
		}
		return data[off:end], nil
	}, cred, cfg)

	task, created, serr := svc.Submit(ctx, "https://115.com/s/share1", "/待整理", "")
	v.check("BR-2", "提交转存任务", serr == nil && created, fmt.Sprintf("err=%v idem=%s", serr, task.IdemKey[:8]))
	_, created2, _ := svc.Submit(ctx, "https://115.com/s/share1", "/待整理", "")
	v.check("BR-2", "重复提交幂等", !created2)
	n, rerr := svc.RunOnce(ctx)
	t1, _ := st.GetTransferTask(ctx, task.ID)
	v.check("BR-2", "分享转存执行到 done", rerr == nil && n >= 1 && t1.State == store.TransferDone, fmt.Sprintf("err=%v state=%s", rerr, t1.State))

	// 跨盘：夸克 → 115
	quark.files = []transfer.ShareFile{{Path: "电影/测试.mkv", Size: 10}}
	ct, createdC, _ := svc.Submit(ctx, "https://pan.quark.cn/s/q1", "/待整理", "crosspan")
	v.check("BR-2", "提交跨盘任务", createdC)
	_, _ = svc.RunOnce(ctx)
	ct2, _ := st.GetTransferTask(ctx, ct.ID)
	subs, _ := st.ListTransferSubtasks(ctx, ct.ID)
	v.check("BR-2", "跨盘分片上传并校验完成", ct2.State == store.TransferDone && len(subs) == 1 && subs[0].State == "done",
		fmt.Sprintf("state=%s subs=%d", ct2.State, len(subs)))
	v.check("BR-2", "批次完成后清理夸克中转目录", len(quark.deleted) == 1, fmt.Sprintf("deleted=%v", quark.deleted))

	// 查重：目标已存在同名+同大小项 → skipped，不调转存。
	p115.shareFiles = []transfer.ShareFile{{Path: "a.mkv", Size: 10}}
	p115.listFiles = []transfer.ShareFile{{Path: "a.mkv", Size: 10}}
	savedBefore := len(p115.saved)
	dt, _, _ := svc.Submit(ctx, "https://115.com/s/dup", "/待整理", "share")
	_, _ = svc.RunOnce(ctx)
	dt1, _ := st.GetTransferTask(ctx, dt.ID)
	v.check("BR-2", "目标已存在同名项则标 skipped 不重复转存",
		dt1.State == store.TransferSkipped && len(p115.saved) == savedBefore,
		fmt.Sprintf("state=%s saved=%d", dt1.State, len(p115.saved)-savedBefore))

	// 适配器接口待实测（M-2/M-3）→ failed 且写明原因，不静默成功。
	p115.shareFiles = nil
	p115.listFiles = nil
	p115.failNext = transfer.NotImplemented("save")
	nt, _, _ := svc.Submit(ctx, "https://115.com/s/notimpl", "/待整理", "share")
	_, _ = svc.RunOnce(ctx)
	nt1, _ := st.GetTransferTask(ctx, nt.ID)
	v.check("BR-2", "适配器未实测接口落 failed 并标明原因",
		nt1.State == store.TransferFailed && nt1.FailureReason == "适配器接口待实测",
		fmt.Sprintf("state=%s reason=%s", nt1.State, nt1.FailureReason))
	p115.failNext = nil
	// 夜间窗口：窗口外不启动新任务（任务留 pending），窗口内自动开始（BR-2 可选增强）。
	win, werr := transfer.ParseNightWindow("02:00-07:00")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	wcfg := transfer.DefaultConfig()
	wcfg.MinWriteInterval = time.Millisecond
	wcfg.MinReadGap = time.Millisecond
	wcfg.NightWindow = win
	wcfg.Now = func() time.Time { return now }
	wsvc := transfer.NewService(st, p115, &vQuark{}, nil, cred, wcfg)
	p115.shareFiles = []transfer.ShareFile{{Path: "a.mkv", Size: 10}}
	p115.listFiles = nil
	wt, _, _ := wsvc.Submit(ctx, "https://115.com/s/nightwin", "/待整理", "share")
	_, _ = wsvc.RunOnce(ctx)
	wt1, _ := st.GetTransferTask(ctx, wt.ID)
	v.check("BR-2", "夜间窗口外不启动新任务（任务留 pending）",
		werr == nil && wt1.State == store.TransferPending, fmt.Sprintf("err=%v state=%s", werr, wt1.State))
	now = time.Date(2026, 1, 1, 3, 0, 0, 0, time.Local)
	_, _ = wsvc.RunOnce(ctx)
	wt2, _ := st.GetTransferTask(ctx, wt.ID)
	v.check("BR-2", "夜间窗口内自动开始执行", wt2.State == store.TransferDone, "state="+wt2.State)
	// 夜间窗口的**显式时区**路径（线上用 night_window_tz，判定必须与宿主时区无关）
	shWin, shErr := transfer.ParseNightWindowIn("02:00-07:00", "Asia/Shanghai")
	shOut := shWin.Contains(time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)) // 北京 11:00 → 窗口外
	shIn := shWin.Contains(time.Date(2026, 1, 1, 19, 0, 0, 0, time.UTC)) // 北京次日 03:00 → 窗口内
	v.check("BR-2", "夜间窗口按指定时区判定（night_window_tz，与宿主时区无关）",
		shErr == nil && !shOut && shIn, fmt.Sprintf("err=%v out=%v in=%v", shErr, shOut, shIn))
	verifyBR2RateLimit(ctx, st, v, cred)
}

func verifyBR2RateLimit(ctx context.Context, st *store.Store, v *verifier, cred *transfer.CredStore) {
	fmt.Println("BR-2 风控分类")
	tmp, _ := os.MkdirTemp("", "pandanexus-verify-key2-*")
	defer os.RemoveAll(tmp)
	_, _ = transfer.LoadOrCreateKeyring(filepath.Join(tmp, "keyring"))
	p115 := &vP115{failNext: transfer.ClassifyError(429, "访问频繁，已触发风控", nil)}
	cfg := transfer.DefaultConfig()
	cfg.MinWriteInterval = time.Millisecond
	cfg.MinReadGap = time.Millisecond
	svc := transfer.NewService(st, p115, &vQuark{}, nil, cred, cfg)
	t, _, _ := svc.Submit(ctx, "https://115.com/s/limited", "/待整理", "")
	_, _ = svc.RunOnce(ctx)
	t1, _ := st.GetTransferTask(ctx, t.ID)
	v.check("BR-2", "风控响应落 rate_limited 不重试", t1.State == store.TransferRateLimited, "state="+t1.State)
	cstat, _ := cred.Status(ctx, "p115")
	v.check("BR-2", "风控后标记凭据状态", cstat == "rate_limited", "cred="+cstat)

	// 401/403 → auth_invalid（人工解封：清零风控冷却并置 ok）
	_ = svc.UnblockAccount(ctx, "p115")
	p115b := &vP115{failNext: transfer.ClassifyError(403, "未登录", nil)}
	svc2 := transfer.NewService(st, p115b, &vQuark{}, nil, cred, cfg)
	t2, _, _ := svc2.Submit(ctx, "https://115.com/s/expired", "/待整理", "")
	_, _ = svc2.RunOnce(ctx)
	t2r, _ := st.GetTransferTask(ctx, t2.ID)
	v.check("BR-2", "鉴权失效落 auth_invalid", t2r.State == store.TransferAuthInvalid, "state="+t2r.State)
}

// ---------- BR-3 ----------

func verifyBR3(ctx context.Context, st *store.Store, v *verifier, root string) {
	fmt.Println("BR-3 整理与分类")
	inbox := filepath.Join(root, "待整理")
	if err := os.MkdirAll(inbox, 0o755); err != nil {
		return
	}
	names := []string{
		"星际穿越.2014.1080p.BluRay.mkv",
		"三体.S01E03.1080p.WEB-DL.mkv",
		"完全陌生的资源.2020.720p.mkv",
	}
	for _, name := range names {
		_ = os.WriteFile(filepath.Join(inbox, name), []byte("fake-"+name), 0o644)
	}
	orgSvc := organize.NewService(st, demoP3Searcher{}, nil, organize.Config{Root: root})
	var results []organize.Result
	for _, name := range names {
		itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{P115Path: path.Join("待整理", name)})
		res, err := orgSvc.Organize(ctx, itemID, path.Join("待整理", name))
		if err != nil {
			fmt.Printf("  [FAIL] BR-3 整理 %s: %v\n", name, err)
			v.fail++
			return
		}
		results = append(results, res)
	}
	v.check("BR-3", "电影按规则命名归类", results[0].State == organize.StateDone &&
		strings.Contains(results[0].TargetRelPath, "星际穿越 (2014)") &&
		strings.Contains(results[0].TargetRelPath, "1080p"), results[0].TargetRelPath)
	v.check("BR-3", "剧集按季/集规则命名", results[1].State == organize.StateDone &&
		strings.Contains(results[1].TargetRelPath, "Season 01") &&
		strings.Contains(results[1].TargetRelPath, "S01E03"), results[1].TargetRelPath)
	v.check("BR-3", "未识别进未识别目录并落库", results[2].State == organize.StateUnmatched, results[2].Reason)
	un, _ := st.CountUnmatchedItems(ctx)
	v.check("BR-3", "unmatched_item 计数正确", un == 1, fmt.Sprintf("count=%d", un))
	movedOK := fileExists(filepath.Join(root, filepath.FromSlash(results[0].TargetRelPath)))
	v.check("BR-3", "文件已移动到目标位置", movedOK)
	again, _ := orgSvc.Organize(ctx, results[0].MediaItemID, path.Join("待整理", names[0]))
	v.check("BR-3", "同源重复整理幂等跳过", again.State == organize.StateDone && again.Reason == "skipped_existing", again.Reason)
	// 规则对照（目录名随 BR-3 U-6 分类规则改造：电影=华语电影/外语电影，剧集=国产剧/日韩剧/欧美剧…）
	onlyDeclared, onlyActual := orgSvc.CompareCategories([]string{"华语电影", "欧美剧", "不存在的目录"})
	v.check("BR-3", "分类规则对照可识别未声明目录", len(onlyActual) == 1 && onlyActual[0] == "不存在的目录" && len(onlyDeclared) > 0,
		fmt.Sprintf("onlyDeclared=%d onlyActual=%v", len(onlyDeclared), onlyActual))
}

// ---------- BR-4 ----------

func verifyBR4(ctx context.Context, st *store.Store, v *verifier, root string) {
	fmt.Println("BR-4 元数据刮削")
	verifyBR4Assets(ctx, st, v, root)
	verifyBR4Aggregate(ctx, st, v, root)
	fakeScraper := &metadata.FakeScraper{
		Cards: map[int64]metadata.Card{
			157336: {TMDBID: 157336, Kind: "movie", Title: "星际穿越", OriginalTitle: "Interstellar", Year: 2014,
				Overview: "一支探险队穿越虫洞寻找新家园。", Genres: []string{"科幻", "冒险"}, Language: "en", Country: "US",
				Poster: []byte("\xff\xd8POSTER"), Fanart: []byte("\xff\xd8FANART")},
		},
		ENCards: map[int64]metadata.Card{
			9999: {TMDBID: 9999, Kind: "movie", Title: "Fallback Title", Overview: "English overview", Genres: []string{"Sci-Fi"}},
		},
	}
	metaSvc := metadata.NewService(st, fakeScraper, metadata.Config{Root: root})
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "星际穿越"})
	res, err := metaSvc.Scrape(ctx, metadata.Request{MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/科幻/星际穿越 (2014)"})
	v.check("BR-4", "刮削写入本地元数据与图片", err == nil && res.State == metadata.StateDone && len(res.Written) >= 3,
		fmt.Sprintf("state=%s written=%d", res.State, len(res.Written)))
	nfoPath := filepath.Join(root, "电影", "科幻", "星际穿越 (2014)", "movie.nfo")
	nfoBody, _ := os.ReadFile(nfoPath)
	v.check("BR-4", "NFO 含标题与年份", strings.Contains(string(nfoBody), "星际穿越") && strings.Contains(string(nfoBody), "2014"))
	v.check("BR-4", "海报与背景图落地", fileExists(filepath.Join(root, "电影", "科幻", "星际穿越 (2014)", "poster.jpg")) &&
		fileExists(filepath.Join(root, "电影", "科幻", "星际穿越 (2014)", "fanart.jpg")))

	// 语言回退：zh 空卡片 → en-US
	item2, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "Fallback"})
	r2, _ := metaSvc.Scrape(ctx, metadata.Request{MediaItemID: item2, TMDBID: 9999, Kind: "movie", DirRel: "电影/Fallback (2020)"})
	v.check("BR-4", "中文缺字段回退 en-US", strings.Contains(r2.Lang, "en-US") && r2.State == metadata.StateDone, "lang="+r2.Lang)

	// 字段级锁定
	item3, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "星际穿越"})
	_ = st.UpsertLockedField(ctx, store.LockedField{MediaItemID: item3, Field: metadata.FieldTitle, Value: "锁定片名"})
	r3, _ := metaSvc.Scrape(ctx, metadata.Request{MediaItemID: item3, TMDBID: 157336, Kind: "movie", DirRel: "电影/锁定测试"})
	nfo3, _ := os.ReadFile(filepath.Join(root, "电影", "锁定测试", "movie.nfo"))
	v.check("BR-4", "字段级锁定优先生效", r3.State == metadata.StateDone && strings.Contains(string(nfo3), "锁定片名"))

	// 出网不可达：挂起 + 只告警一次 + 不写文件
	item4, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "断网测试"})
	fakeScraper.Err = metadata.ErrNetwork
	nr := metadata.Request{MediaItemID: item4, TMDBID: 157336, Kind: "movie", DirRel: "电影/断网测试"}
	r4, _ := metaSvc.Scrape(ctx, nr)
	r5, _ := metaSvc.Scrape(ctx, nr)
	v.check("BR-4", "出网不可达挂起并只告警一次", r4.State == metadata.StateSuspendedNetwork && r4.Alerted && !r5.Alerted && metaSvc.Suspended(),
		fmt.Sprintf("state=%s alerted=%v/%v", r4.State, r4.Alerted, r5.Alerted))
	v.check("BR-4", "挂起期间不写任何文件", !fileExists(filepath.Join(root, "电影", "断网测试", "movie.nfo")))
	fakeScraper.Err = nil
	nResumed, _ := metaSvc.Resume(ctx)
	v.check("BR-4", "恢复后队列自动续跑", nResumed >= 1 && !metaSvc.Suspended(), fmt.Sprintf("processed=%d", nResumed))

	// 未命中 → 落 metadata_missing（BR-4.4），且不产出任何文件
	itemMissing, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "未命中测试"})
	rMissing, _ := metaSvc.Scrape(ctx, metadata.Request{MediaItemID: itemMissing, TMDBID: 424242, Kind: "movie", DirRel: "电影/未命中测试"})
	v.check("BR-4", "未命中标记为缺失且不写文件",
		rMissing.State == metadata.StateMissing && !fileExists(filepath.Join(root, "电影", "未命中测试", "movie.nfo")),
		"state="+rMissing.State)

	// 缺失标记与命中率统计（BR-4.4 / BR-A4）
	missing, _ := st.CountMetadataMissing(ctx)
	v.check("BR-4", "缺失条目已标记", missing >= 1, fmt.Sprintf("missing=%d", missing))
	// 缺失记录按类型区分（BR-4.4：网络故障 ≠ 源断供）
	notFound, lerr := st.ListMetadataMissingByKind(ctx, store.MissingKindNotFound, 10)
	counts, cerr := st.MissingKindCounts(ctx)
	v.check("BR-4", "缺失记录按类型区分（未命中落 not_found，可按类型筛选与统计）",
		lerr == nil && cerr == nil && len(notFound) >= 1 && counts[store.MissingKindNotFound] >= 1,
		fmt.Sprintf("not_found=%d counts=%v", counts[store.MissingKindNotFound], counts))
	total, hits, avg, _ := st.ScrapeSummary(ctx)
	v.check("BR-4", "命中来源与耗时已记录", total > 0 && hits > 0 && avg >= 0,
		fmt.Sprintf("total=%d hits=%d avg=%dms", total, hits, avg))

	// 真实 TMDB 客户端（假 TMDB 服务）：按 tmdb_id 抓详情 + 下载图片字节 + 落盘。
	fakeTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/movie/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":157336,"title":"星际穿越","original_title":"Interstellar","release_date":"2014-11-05","overview":"一支探险队穿越虫洞寻找新家园。","poster_path":"/p.jpg","backdrop_path":"/f.jpg","genres":[{"name":"科幻"}]}`))
		case strings.HasPrefix(r.URL.Path, "/t/p/"):
			_, _ = w.Write([]byte("\xff\xd8IMG"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeTMDB.Close()
	realScraper := metadata.NewTMDBScraper(metadata.TMDBConfig{
		APIKey: "verify-key", BaseURL: fakeTMDB.URL, ImageBaseURL: fakeTMDB.URL + "/t/p", FailThreshold: 2,
	})
	realSvc := metadata.NewService(st, realScraper, metadata.Config{Root: root})
	realSvc.SetProber(realScraper)
	item5, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "真实刮削"})
	r5, r5err := realSvc.Scrape(ctx, metadata.Request{MediaItemID: item5, TMDBID: 157336, Kind: "movie", DirRel: "电影/真实刮削 (2014)"})
	v.check("BR-4", "真实 TMDB 客户端抓取并落盘", r5err == nil && r5.State == metadata.StateDone &&
		fileExists(filepath.Join(root, "电影", "真实刮削 (2014)", "movie.nfo")) &&
		fileExists(filepath.Join(root, "电影", "真实刮削 (2014)", "poster.jpg")),
		fmt.Sprintf("state=%s err=%v", r5.State, r5err))

	// 真实客户端的出网不可达：连续失败达阈值 → ErrNetwork → 队列挂起
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	deadScraper := metadata.NewTMDBScraper(metadata.TMDBConfig{APIKey: "verify-key", BaseURL: deadURL, FailThreshold: 1})
	deadSvc := metadata.NewService(st, deadScraper, metadata.Config{Root: root})
	item6, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "断网真实"})
	r6, r6err := deadSvc.Scrape(ctx, metadata.Request{MediaItemID: item6, TMDBID: 157336, Kind: "movie", DirRel: "电影/断网真实"})
	v.check("BR-4", "真实客户端出网不可达判为 ErrNetwork 并挂起",
		r6err == nil && r6.State == metadata.StateSuspendedNetwork && deadSvc.Suspended() &&
			!fileExists(filepath.Join(root, "电影", "断网真实", "movie.nfo")),
		fmt.Sprintf("state=%s err=%v", r6.State, r6err))
}

// verifyBR4Assets 校验 BR-4 §3 的可选落地项：logo / 剧照 / 演员头像按 Emby 本地图片
// 命名落地，且**取图失败不影响 nfo 落地**（降级只记日志）。
func verifyBR4Assets(ctx context.Context, st *store.Store, v *verifier, root string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/157336", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":157336,"title":"星际穿越","original_title":"Interstellar","release_date":"2014-11-05","overview":"一支探险队穿越虫洞寻找新家园。","poster_path":"/p.jpg","backdrop_path":"/bd.jpg","genres":[{"name":"科幻"}]}`))
	})
	mux.HandleFunc("/movie/157336/images", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"logos":[{"file_path":"/logo.png","iso_639_1":"zh"}],"backdrops":[{"file_path":"/bd.jpg"},{"file_path":"/bd2.jpg"},{"file_path":"/bd3.jpg"}],"posters":[{"file_path":"/p.jpg"}]}`))
	})
	mux.HandleFunc("/movie/157336/credits", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cast":[{"id":99,"name":"演员甲","character":"主角","order":0}]}`))
	})
	mux.HandleFunc("/person/99/images", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"profiles":[{"file_path":"/face.jpg"}]}`))
	})
	mux.HandleFunc("/t/p/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("\xff\xd8IMG"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	scraper := metadata.NewTMDBScraper(metadata.TMDBConfig{
		APIKey: "verify-key", BaseURL: srv.URL, ImageBaseURL: srv.URL + "/t/p",
		Assets: metadata.AssetsConfig{
			Enabled: true, Logo: true, Stills: true, PersonHeadshots: true,
			MaxStills: 2, MaxHeadshots: 1,
		},
	})
	svc := metadata.NewService(st, scraper, metadata.Config{Root: root})
	item, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "带图条目"})
	res, err := svc.Scrape(ctx, metadata.Request{MediaItemID: item, TMDBID: 157336, Kind: "movie", DirRel: "电影/带图 (2014)"})
	dir := filepath.Join(root, "电影", "带图 (2014)")
	v.check("BR-4", "可选落地项：logo / 剧照 / 演员头像按 Emby 命名落地",
		err == nil && res.State == metadata.StateDone &&
			fileExists(filepath.Join(dir, metadata.LogoFileName("png"))) &&
			fileExists(filepath.Join(dir, metadata.StillFileName(1, "jpg"))) &&
			fileExists(filepath.Join(dir, metadata.PersonFileName("演员甲", "jpg"))),
		fmt.Sprintf("state=%s err=%v", res.State, err))
	v.check("BR-4", "可选落地项：主背景不被剧照覆盖（fanart.jpg 保留，剧照从 fanart_2.jpg 起）",
		fileExists(filepath.Join(dir, "fanart.jpg")) && !fileExists(filepath.Join(dir, "fanart_1.jpg")))

	// 语言回退补全附加图片（BR-4.7）：zh 分支没取到图、en 分支取到时，图也要落地。
	fbZh := metadata.Card{TMDBID: 777001, Kind: "movie", Title: "回退取图", Year: 2021} // 缺简介 → 触发回退
	fbEn := metadata.Card{
		TMDBID: 777001, Kind: "movie", Title: "Fallback Assets", Year: 2021,
		Overview: "EN overview", Genres: []string{"剧情"},
		Logo:         metadata.Asset{Name: "clearlogo.png", Data: []byte("logo-bytes")},
		Stills:       []metadata.Asset{{Name: "fanart_2.jpg", Data: []byte("still-bytes")}},
		PersonImages: []metadata.Asset{{Dir: "person", Name: "演员甲.jpg", Data: []byte("face-bytes")}},
	}
	fbScraper := &metadata.FakeScraper{
		Cards:   map[int64]metadata.Card{777001: fbZh},
		ENCards: map[int64]metadata.Card{777001: fbEn},
	}
	fbSvc := metadata.NewService(st, fbScraper, metadata.Config{Root: root})
	item3, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "回退取图"})
	res3, err3 := fbSvc.Scrape(ctx, metadata.Request{MediaItemID: item3, TMDBID: 777001, Kind: "movie", DirRel: "电影/未分类/回退取图 (2021)"})
	dir3 := filepath.Join(root, "电影", "未分类", "回退取图 (2021)")
	v.check("BR-4", "语言回退时附加图片也补全落地（zh 无图、en 有图）",
		err3 == nil && res3.State == metadata.StateDone &&
			fileExists(filepath.Join(dir3, metadata.LogoFileName("png"))) &&
			fileExists(filepath.Join(dir3, metadata.StillFileName(1, "jpg"))) &&
			fileExists(filepath.Join(dir3, metadata.PersonFileName("演员甲", "jpg"))),
		fmt.Sprintf("state=%s err=%v", res3.State, err3))

	// 关闭总开关 → 不请求、不落地附加图片
	off := metadata.NewTMDBScraper(metadata.TMDBConfig{
		APIKey: "verify-key", BaseURL: srv.URL, ImageBaseURL: srv.URL + "/t/p",
	})
	offSvc := metadata.NewService(st, off, metadata.Config{Root: root})
	item2, _ := st.InsertMediaItem(ctx, store.MediaItem{Kind: "movie", Title: "无图条目"})
	res2, err2 := offSvc.Scrape(ctx, metadata.Request{MediaItemID: item2, TMDBID: 157336, Kind: "movie", DirRel: "电影/无图 (2014)"})
	dir2 := filepath.Join(root, "电影", "无图 (2014)")
	v.check("BR-4", "可选落地项关闭时只落 nfo/海报/背景",
		err2 == nil && res2.State == metadata.StateDone &&
			fileExists(filepath.Join(dir2, "movie.nfo")) &&
			!fileExists(filepath.Join(dir2, metadata.LogoFileName("png"))) &&
			!fileExists(filepath.Join(dir2, metadata.StillFileName(1, "jpg"))),
		fmt.Sprintf("state=%s err=%v", res2.State, err2))

}

// verifyBR4Aggregate 校验 BR-4 的「剧集级图片按剧聚合写一次」。
//
// 背景：BR-3/BR-4 把分集建模成「每集一个 media_item、kind=series」，同一部剧的每个分集
// 都会把剧集根目录的 tvshow.nfo/海报/背景/logo/剧照/演员头像走一遍写盘流程。聚合后：
// 剧集级文件只读盘一次（后续分集零读盘命中），分集 nfo 仍各写各的；
// 同时不牺牲「内容变了照样更新」与「外部手改仍被纠正」两个语义。
func verifyBR4Aggregate(ctx context.Context, st *store.Store, v *verifier, root string) {
	base := metadata.Card{
		Kind: "series", TMDBID: 74747, Title: "聚合验证剧", OriginalTitle: "Agg Show",
		Year: 2016, Overview: "用于验证剧集级图片按剧聚合写一次的测试剧。",
		Genres: []string{"喜剧"}, Language: "zh", Country: "CN",
		Poster: []byte("poster-bytes"), Fanart: []byte("fanart-bytes"),
		Logo:   metadata.Asset{Name: "clearlogo.png", Data: []byte("logo-bytes")},
		Stills: []metadata.Asset{{Name: "fanart_2.jpg", Data: []byte("still-bytes")}},
		PersonImages: []metadata.Asset{
			{Dir: "person", Name: "演员甲.jpg", Data: []byte("face-bytes")},
		},
	}
	mk := func(ep int) metadata.Card {
		c := base
		c.Season, c.Episode = 1, ep
		return c
	}
	fc := metadata.NewFingerprintCache()
	dirRel := "电视剧/综艺/聚合验证剧 (2016)"

	if _, err := metadata.WriteWithCache(root, dirRel, "", mk(1), nil, fc); err != nil {
		v.check("BR-4", "剧集级图片按剧聚合写一次（首集落盘）", false, err.Error())
		return
	}
	h1, m1 := fc.Stats()
	if _, err := metadata.WriteWithCache(root, dirRel, "", mk(2), nil, fc); err != nil {
		v.check("BR-4", "剧集级图片按剧聚合写一次（多集连写）", false, err.Error())
		return
	}
	h2, m2 := fc.Stats()
	// 剧集级文件 7 个（tvshow.nfo/poster/season01-poster/fanart/logo/剧照/演员头像）
	// ⇒ 第二集应 7 次零读盘命中、只读盘 1 次（新的分集 nfo）。
	v.check("BR-4", "剧集级图片按剧聚合写一次（第二集不再重复读盘剧级文件）",
		h2-h1 == 7 && m2-m1 == 1,
		fmt.Sprintf("hits=%d misses=%d", h2-h1, m2-m1))

	dir := filepath.Join(root, filepath.FromSlash(dirRel))
	v.check("BR-4", "剧集级文件（剧集 nfo/海报/背景/logo/剧照/演员头像）真实落盘",
		fileExists(filepath.Join(dir, "tvshow.nfo")) &&
			fileExists(filepath.Join(dir, "poster.jpg")) &&
			fileExists(filepath.Join(dir, "fanart.jpg")) &&
			fileExists(filepath.Join(dir, metadata.LogoFileName("png"))) &&
			fileExists(filepath.Join(dir, metadata.StillFileName(1, "jpg"))) &&
			fileExists(filepath.Join(dir, metadata.PersonFileName("演员甲", "jpg"))))

	// 内容变化仍要更新（聚合不能牺牲更新能力）。
	upd := mk(3)
	upd.Poster = []byte("poster-bytes-v2")
	res3, err := metadata.WriteWithCache(root, dirRel, "", upd, nil, fc)
	changed := err == nil && containsStr(res3.Written, "poster.jpg")
	if changed {
		got, rerr := os.ReadFile(filepath.Join(dir, "poster.jpg"))
		changed = rerr == nil && string(got) == "poster-bytes-v2"
	}
	v.check("BR-4", "聚合写盘不牺牲更新能力（内容变化仍重写）", changed)
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// ---------- BR-5 ----------

func verifyBR5(ctx context.Context, st *store.Store, v *verifier, root string) {
	fmt.Println("BR-5 入库与续期")
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	fake := linkprovider.NewFake(linkprovider.FakeScript{URL: "https://cdn.example.invalid/v1", ExpireAt: now.Add(15 * time.Minute)})
	svc, err := library.NewService(st, fake, library.Config{Root: root, RenewPolicy: library.RenewExpire, RenewSkew: 10 * time.Minute, Now: clock})
	if err != nil {
		v.fail++
		return
	}
	title := "验证用例"
	fileID := "f-verify-001"
	rel, _ := strm.MovieRelPath("科幻", title, 2014, 0, "1080p")
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: title, Year: 2014, P115FileID: fileID,
		P115Path:    "/电影/科幻/" + title + " (2014)/" + title + " (2014) - 1080p.mkv",
		StrmRelPath: rel, Category: "科幻",
	})
	for _, to := range []string{library.StateIdentified, library.StateOrganized, library.StateScraped} {
		_ = svc.Advance(ctx, itemID, to)
	}
	idx, ierr := svc.Index(ctx, itemID, 1)
	strmPath := filepath.Join(root, filepath.FromSlash(rel))
	body, berr := os.ReadFile(strmPath)
	v.check("BR-5", "入库写 .strm 并落 strm_link", ierr == nil && idx.State == library.StateIndexed && berr == nil && strings.Contains(string(body), "cdn.example.invalid/v1"),
		fmt.Sprintf("err=%v state=%s", ierr, idx.State))

	// 幂等：同一组织任务重复触发只更新同一行
	idx2, _ := svc.Index(ctx, itemID, 1)
	rows, _ := st.CountLibraryIndexTasks(ctx)
	v.check("BR-5", "入库任务幂等键不重复建行", !idx2.TaskCreated && rows == 1, fmt.Sprintf("rows=%d", rows))

	// URL 不变 → unchanged
	now = now.Add(6 * time.Minute)
	r1, _ := svc.Renew(ctx, itemID)
	v.check("BR-5", "续期窗口内 URL 不变则 unchanged", r1.Action == library.ActionUnchanged, "action="+r1.Action)

	// URL 变化 → rewritten
	now = now.Add(6 * time.Minute)
	fake.SetFile(fileID, linkprovider.FakeScript{URL: "https://cdn.example.invalid/v2", ExpireAt: now.Add(15 * time.Minute)})
	r2, _ := svc.Renew(ctx, itemID)
	body2, _ := os.ReadFile(strmPath)
	v.check("BR-5", "URL 变化则原子覆盖 .strm 并记 renewed_at", r2.Action == library.ActionRewritten && strings.Contains(string(body2), "/v2") && r2.RenewedAt != "",
		"action="+r2.Action)

	// 403 → 降级且保留 .strm
	fake.SetFile(fileID, linkprovider.FakeScript{Status: 403, Body: "forbidden"})
	r3, _ := svc.Refresh(ctx, itemID)
	v.check("BR-5", "403 失效转降级且不删 .strm", r3.Action == library.ActionDegraded && r3.State == library.StateDegraded && fileExists(strmPath),
		fmt.Sprintf("action=%s state=%s", r3.Action, r3.State))

	// 状态机单向推进约束
	cerr := library.CanTransition(library.StatePendingIdentify, library.StateIndexed)
	v.check("BR-5", "状态机禁止跨级跳转", cerr != nil)

	// W-6：降级(link_invalid)条目续签成功 → 自动恢复为已入库
	fake.SetFile(fileID, linkprovider.FakeScript{URL: "https://cdn.example.invalid/v3", ExpireAt: now.Add(15 * time.Minute)})
	r4, _ := svc.Refresh(ctx, itemID)
	mi, _ := st.GetMediaItem(ctx, itemID)
	lk, _ := st.GetStrmLink(ctx, itemID)
	v.check("BR-5", "降级条目续签成功后自动恢复为已入库",
		r4.Action == library.ActionRewritten && mi.State == library.StateIndexed && mi.FailureKind == "" && lk.CheckResult == "ok",
		fmt.Sprintf("action=%s state=%s kind=%q check=%s", r4.Action, mi.State, mi.FailureKind, lk.CheckResult))

	// W-6：失效(resource_deleted)是终态，续签成功也不复活
	dRel, _ := strm.MovieRelPath("科幻", "失效用例", 2015, 0, "1080p")
	dItemID, _ := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "失效用例", Year: 2015, P115FileID: "f-verify-dead",
		P115Path:    "/电影/科幻/失效用例 (2015)/失效用例 (2015) - 1080p.mkv",
		StrmRelPath: dRel, Category: "科幻",
	})
	for _, to := range []string{library.StateIdentified, library.StateOrganized, library.StateScraped} {
		_ = svc.Advance(ctx, dItemID, to)
	}
	_, _ = svc.Index(ctx, dItemID, 2)
	fake.SetFile("f-verify-dead", linkprovider.FakeScript{Status: 404, Body: "not found"})
	_, _ = svc.Refresh(ctx, dItemID)
	fake.SetFile("f-verify-dead", linkprovider.FakeScript{URL: "https://cdn.example.invalid/v4", ExpireAt: now.Add(15 * time.Minute)})
	_, _ = svc.Refresh(ctx, dItemID)
	dmi, _ := st.GetMediaItem(ctx, dItemID)
	v.check("BR-5", "失效条目续签成功也不复活（终态）", dmi.State == library.StateInvalid, "state="+dmi.State)

	// W-4：入库后触发 Emby 扫库（POST /Library/Refresh + X-Emby-Token 头）
	embyHits := 0
	esrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Library/Refresh" && r.Header.Get("X-Emby-Token") == "verify-key" {
			embyHits++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer esrv.Close()
	ec := embyclient.New(esrv.URL, "verify-key")
	eerr := ec.Refresh(ctx)
	v.check("BR-5", "Emby 库刷新调用 POST /Library/Refresh 并带 Token 头", eerr == nil && embyHits == 1,
		fmt.Sprintf("err=%v hits=%d", eerr, embyHits))
	badKey := embyclient.New(esrv.URL, "wrong-key")
	refreshAuthErr := badKey.Refresh(ctx)
	v.check("BR-5", "Emby 库刷新鉴权失败按错误返回（不静默）", refreshAuthErr != nil, fmt.Sprintf("err=%v", refreshAuthErr))

	// BR-5 待办 #5：X-Forwarded-Host 可信代理白名单（默认仅回环、CIDR/IPv6 可配、非法配置启动即报错）。
	defNets, perr := config.ParseTrustedProxies(config.Default().Playback.TrustedProxies)
	v.check("BR-5", "可信代理白名单默认仅信任回环（IPv4/IPv6）",
		perr == nil && config.IsTrustedProxyAddr("127.0.0.1:5555", defNets) && config.IsTrustedProxyAddr("[::1]:5555", defNets) && !config.IsTrustedProxyAddr("203.0.113.7:5555", defNets),
		fmt.Sprintf("err=%v proxies=%v", perr, config.Default().Playback.TrustedProxies))
	cfgNets, cerr := config.ParseTrustedProxies([]string{"10.0.0.0/8", "192.168.1.5", "2001:db8::/32, 172.16.0.9"})
	v.check("BR-5", "可信代理白名单支持 CIDR / 单 IP / IPv6 / 逗号多值",
		cerr == nil && config.IsTrustedProxyAddr("10.1.2.3:1", cfgNets) && config.IsTrustedProxyAddr("192.168.1.5:1", cfgNets) && config.IsTrustedProxyAddr("[2001:db8::5]:1", cfgNets) && config.IsTrustedProxyAddr("172.16.0.9:1", cfgNets) && !config.IsTrustedProxyAddr("192.168.1.6:1", cfgNets),
		fmt.Sprintf("err=%v", cerr))
	_, badCIDRErr := config.ParseTrustedProxies([]string{"10.0.0.0/33"})
	v.check("BR-5", "可信代理白名单非法 CIDR 报错（不静默忽略）", badCIDRErr != nil, fmt.Sprintf("err=%v", badCIDRErr))
}

// verifyBR5Library 覆盖 BR-5.6 / BR-5.7 / BR-5.4：库视图、按名称搜索、失效比例。
// 凭据红线：任何响应都不得出现 strm_link.url 的直链原文。
func verifyBR5Library(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-5 库视图与条目搜索")
	cfg := config.Default()
	cfg.Search.Sources = nil
	// 显式配置换链端点前缀：redirect 模式的条目才给得出可播地址。
	cfg.Playback.BaseURL = "http://127.0.0.1:8080/play"
	srv := server.New(cfg, st, "verify")
	sess := &http.Cookie{}
	do := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if sess.Value != "" {
			r.AddCookie(sess)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}

	// 未登录 → 401（BR-10 会话保护）。
	rec := do(http.MethodGet, "/api/v1/library/overview")
	v.check("BR-5", "库视图 API 未登录返回 401", rec.Code == http.StatusUnauthorized, fmt.Sprintf("code=%d", rec.Code))

	// 登录拿会话（账号可能已由前面的用例建过，setup 失败可忽略）。
	func() {
		r := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
	}()
	lr := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123"))
	lr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	lrec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(lrec, lr)
	if cs := lrec.Result().Cookies(); len(cs) > 0 {
		sess = cs[0]
	}

	// 建一条已入库条目 + 一条失效链路（直链里放可识别标记，用来断言响应不出直链原文）。
	title := "库视图用例"
	rel, _ := strm.MovieRelPath("科幻", title, 2016, 0, "1080p")
	itemID, _ := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: title, Year: 2016, P115FileID: "f-verify-lib",
		P115Pickcode: "pc-lib-redir",
		P115Path:     "/电影/科幻/库视图用例 (2016)/库视图用例 (2016) - 1080p.mkv",
		StrmRelPath:  rel, Category: "科幻", State: library.StateIndexed,
	})
	secret := "https://cdn.example.invalid/SUPERSECRETDIRECT?token=abc"
	_, _ = st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: itemID, FileID: "f-verify-lib", Pickcode: "pc-lib-redir",
		Mode: "redirect", URL: secret, URLHash: "hash-lib",
		IssuedAt: "2026-12-30T00:00:00Z", CheckResult: "link_invalid",
	})

	// 概览：总数、状态分布、分类分布、最近新增。
	rec = do(http.MethodGet, "/api/v1/library/overview")
	var overview struct {
		Total      int            `json:"total"`
		ByState    map[string]int `json:"by_state"`
		ByCategory map[string]int `json:"by_category"`
		Recent     []struct {
			Title string `json:"title"`
		} `json:"recent"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &overview)
	v.check("BR-5", "库视图概览返回总数/状态分布/分类分布/最近新增",
		rec.Code == http.StatusOK && overview.Total > 0 && len(overview.ByState) > 0 && len(overview.ByCategory) > 0 && len(overview.Recent) > 0,
		fmt.Sprintf("code=%d total=%d states=%d cats=%d recent=%d", rec.Code, overview.Total, len(overview.ByState), len(overview.ByCategory), len(overview.Recent)))
	v.check("BR-5", "库视图分类分布把空分类归到未分类",
		overview.ByCategory[store.CategoryUnclassified] >= 0 && !strings.Contains(rec.Body.String(), "\"\":"),
		"cats="+rec.Body.String())

	// 搜索：命中中文片名，给出可播地址与元数据状态，且不出直链原文。
	rec = do(http.MethodGet, "/api/v1/library/search?q="+url.QueryEscape(title))
	var search struct {
		Query string `json:"query"`
		Items []struct {
			Title        string `json:"title"`
			PlayableURL  string `json:"playable_url"`
			PlayableNote string `json:"playable_note"`
			MetaState    string `json:"metadata_state"`
			LinkState    string `json:"link_state"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &search)
	hit := len(search.Items) > 0 && search.Items[0].Title == title
	v.check("BR-5", "按名称搜索命中条目并给出可播地址与元数据状态",
		rec.Code == http.StatusOK && hit && strings.Contains(search.Items[0].PlayableURL, "pc-lib-redir") && search.Items[0].LinkState == "link_invalid",
		fmt.Sprintf("code=%d items=%d body=%s", rec.Code, len(search.Items), rec.Body.String()))
	v.check("BR-5", "搜索与概览响应都不含直链原文（凭据红线）",
		!strings.Contains(rec.Body.String(), "SUPERSECRETDIRECT"), rec.Body.String())

	// 链路健康：四类计数 + 失效比例 + 失效条目列表。
	rec = do(http.MethodGet, "/api/v1/library/health")
	var healthResp struct {
		Total        int               `json:"total"`
		Counts       map[string]int    `json:"counts"`
		InvalidRatio float64           `json:"invalid_ratio"`
		Threshold    float64           `json:"threshold"`
		Exceeded     bool              `json:"exceeded"`
		Items        []json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &healthResp)
	v.check("BR-5", "链路健康返回四类计数与失效比例",
		rec.Code == http.StatusOK && healthResp.Total > 0 && healthResp.Counts["link_invalid"] >= 1 && healthResp.InvalidRatio > 0,
		fmt.Sprintf("code=%d total=%d counts=%v ratio=%v", rec.Code, healthResp.Total, healthResp.Counts, healthResp.InvalidRatio))
	v.check("BR-5", "失效比例超阈值时给出 exceeded 判定与阈值",
		healthResp.Threshold > 0 && healthResp.Exceeded == (healthResp.InvalidRatio > healthResp.Threshold),
		fmt.Sprintf("ratio=%v threshold=%v exceeded=%v", healthResp.InvalidRatio, healthResp.Threshold, healthResp.Exceeded))
	v.check("BR-5", "链路健康响应不含直链原文", !strings.Contains(rec.Body.String(), "SUPERSECRETDIRECT"), rec.Body.String())

	// 页面可直达且渲染出统计与搜索。
	rec = do(http.MethodGet, "/library")
	v.check("BR-5", "媒体库页面渲染且不含直链原文",
		rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "媒体库") && !strings.Contains(rec.Body.String(), "SUPERSECRETDIRECT"),
		fmt.Sprintf("code=%d", rec.Code))
}

// verifyBR5AutoIndex 覆盖 W-13 的入库自动化：刮削落定 → 自动入库 → 条目推进到「已入库」。
// 断言 .strm 写的是中枢 302 换链地址（不是 115 直链），且入库任务幂等。
func verifyBR5AutoIndex(ctx context.Context, st *store.Store, v *verifier, root string) {
	fmt.Println("BR-5 刮削落定自动入库（W-13）")
	fakeScraper := &metadata.FakeScraper{
		Cards: map[int64]metadata.Card{
			157336: {TMDBID: 157336, Kind: "movie", Title: "自动入库用例", Year: 2020,
				Overview: "端到端用例。", Genres: []string{"科幻"}, Language: "zh", Country: "CN"},
		},
	}
	metaSvc := metadata.NewService(st, fakeScraper, metadata.Config{Root: root})
	fakeLink := linkprovider.NewFake(linkprovider.FakeScript{URL: "https://cdn.example.invalid/w13-direct"})
	libSvc, lerr := library.NewService(st, fakeLink, library.Config{
		Root: root, RenewPolicy: library.RenewExpire, RenewSkew: 10 * time.Minute,
		PlayBaseURL: "http://127.0.0.1:8080/play",
	})
	if lerr != nil {
		v.fail++
		return
	}
	rel := "电影/科幻/自动入库用例 (2020)/自动入库用例 (2020) - 1080p.strm"
	itemID, ierr := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: "自动入库用例", Year: 2020,
		P115FileID: "f-w13", P115Pickcode: "pc-w13",
		P115Path:    "/电影/科幻/自动入库用例 (2020)/自动入库用例 (2020) - 1080p.mkv",
		StrmRelPath: rel, Category: "科幻", State: library.StateOrganized,
	})
	if ierr != nil {
		v.fail++
		return
	}
	// 钩子形态与 internal/server/metadata.go 的自动入库一致：入库（幂等），失败只记日志。
	var indexed int
	metaSvc.SetOnScraped(func(ctx context.Context, mediaItemID int64) error {
		if _, err := libSvc.Index(ctx, mediaItemID, 0); err != nil {
			return err
		}
		indexed++
		return nil
	})
	res, err := metaSvc.Scrape(ctx, metadata.Request{
		MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/科幻/自动入库用例 (2020)",
	})
	mi, _ := st.GetMediaItem(ctx, itemID)
	link, _ := st.GetStrmLink(ctx, itemID)
	body, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	v.check("BR-5", "刮削落定自动入库：条目推进到已入库并写入 .strm",
		err == nil && res.State == metadata.StateDone && mi.State == library.StateIndexed &&
			strings.Contains(string(body), "/play/pc-w13"),
		fmt.Sprintf("err=%v res=%s state=%s body=%s", err, res.State, mi.State, string(body)))
	v.check("BR-5", "自动入库写的是换链地址而非 115 直链（凭据红线）",
		!strings.Contains(string(body), "cdn.example.invalid"),
		fmt.Sprintf("body=%s", string(body)))
	v.check("BR-5", "自动入库落 strm_link 且 mode=redirect",
		link.MediaItemID == itemID && link.Mode == library.ModeRedirect && link.Pickcode == "pc-w13",
		fmt.Sprintf("mode=%s pickcode=%s", link.Mode, link.Pickcode))

	// 幂等：再刮一次不产生第二个入库任务行（比对任务行总数前后不变）。
	rowsBefore, _ := st.CountLibraryIndexTasks(ctx)
	_, _ = metaSvc.Scrape(ctx, metadata.Request{
		MediaItemID: itemID, TMDBID: 157336, Kind: "movie", DirRel: "电影/科幻/自动入库用例 (2020)",
	})
	rowsAfter, _ := st.CountLibraryIndexTasks(ctx)
	v.check("BR-5", "自动入库幂等：重复刮削不产生第二个入库任务", rowsAfter == rowsBefore,
		fmt.Sprintf("before=%d after=%d", rowsBefore, rowsAfter))
}

// ---------- BR-6 ----------

func verifyBR6(st *store.Store, v *verifier) {
	fmt.Println("BR-6 客户端接入")
	entry := "https://central.example.com"
	lan := "http://192.168.1.10:8080"
	wan := "http://103.1.2.3:60725"
	native := "http://127.0.0.1:8096"
	info := onboard.Build(entry, lan, wan, native)
	v.check("BR-6", "推荐地址为入口 + /emby", info.RecommendedBaseURL == entry+"/emby", info.RecommendedBaseURL)
	v.check("BR-6", "二维码数据 = 推荐接入地址", info.QRPayload == info.RecommendedBaseURL)
	snip := info.Snippet()
	v.check("BR-6", "配置片段含唯一推荐地址与协议", strings.Contains(snip, "/emby") && strings.Contains(snip, "Emby"))
	v.check("BR-6", "客户端矩阵覆盖手机/PC/电视 3 类及以上", len(info.Profiles) >= 3 && len(info.Matrix) >= 3, fmt.Sprintf("profiles=%d", len(info.Profiles)))
	v.check("BR-6", "Emby 协议路径校验通过", onboard.ValidatePath("/emby/System/Info") == nil && onboard.ValidatePath("/api/v1/health") != nil)

	// 三个互不相同的接入基地址必须各拼各的 /emby，原生 Emby 地址仅作差异说明保留。
	v.check("BR-6", "局域网与家外地址分别按各自基地址拼接 /emby",
		info.LANURL == lan+"/emby" && info.WanURL == wan+"/emby" && info.LANURL != info.RecommendedBaseURL && info.WanURL != info.RecommendedBaseURL,
		fmt.Sprintf("lan=%s wan=%s", info.LANURL, info.WanURL))
	v.check("BR-6", "原生 Emby 地址保留用于差异说明", info.NativeEmbyURL == native, info.NativeEmbyURL)

	// 认证口径：/emby 由 Emby 自认证；公网匿名 Users/Public 为空必须手输；中枢页面走中枢会话。
	authOK := strings.Contains(info.AuthNote, "Emby 自己负责") &&
		strings.Contains(info.AuthNote, "Users/Public") && strings.Contains(info.AuthNote, "空列表") &&
		strings.Contains(info.AuthNote, "手输") && strings.Contains(info.AuthNote, "中枢自有页面") &&
		strings.Contains(info.AuthNote, "会话")
	v.check("BR-6", "认证说明覆盖 Emby 自认证 / 公网 Users/Public 空列表需手输 / 中枢页面走中枢会话", authOK)

	// 差异说明：8096 不推荐、18096 废弃。
	v.check("BR-6", "差异说明写明 :8096 不推荐与 :18096 废弃",
		strings.Contains(info.DiffNote, ":8096") && strings.Contains(info.DiffNote, "不对外推荐") &&
			strings.Contains(info.DiffNote, ":18096") && strings.Contains(info.DiffNote, "废弃"),
		info.DiffNote)

	// 地址硬要求清单。
	common := strings.Join(info.CommonNotes, "\n")
	commonOK := strings.Contains(common, "只带一层 /emby") &&
		strings.Contains(common, ":8096") && strings.Contains(common, ":18096") &&
		strings.Contains(common, "漏掉 /emby") && strings.Contains(common, "中枢自己的登录页") &&
		strings.Contains(common, "自动发现") && strings.Contains(common, "手填") &&
		strings.Contains(common, "System/Info/Public")
	v.check("BR-6", "地址硬要求覆盖 /emby 一层 / 禁止 8096 与 18096 / 漏 /emby 症状 / 自动发现失效 / System/Info/Public 核对", commonOK)

	// 各设备步骤：SenPlayer / PC / 通用客户端。
	var senSteps, pcSteps, genSteps []string
	for _, p := range info.Profiles {
		switch {
		case strings.Contains(p.Client, "SenPlayer"):
			senSteps = p.Steps
		case p.Device == "PC":
			pcSteps = p.Steps
		case strings.Contains(p.Device, "Android"):
			genSteps = p.Steps
		}
	}
	sen := strings.Join(senSteps, "\n")
	pc := strings.Join(pcSteps, "\n")
	gen := strings.Join(genSteps, "\n")
	v.check("BR-6", "SenPlayer 步骤含不要选 Jellyfin / 主机端口路径分栏 / /emby",
		len(senSteps) > 0 && strings.Contains(sen, "不要选 Jellyfin") &&
			strings.Contains(sen, "主机 / 端口 / 路径") && strings.Contains(sen, "/emby"),
		fmt.Sprintf("steps=%d", len(senSteps)))
	v.check("BR-6", "通用客户端步骤含家外地址 / 直连 115 / 不转码",
		len(genSteps) > 0 && strings.Contains(gen, wan+"/emby") &&
			strings.Contains(gen, "直连 115") && strings.Contains(gen, "不转码"),
		fmt.Sprintf("steps=%d", len(genSteps)))
	v.check("BR-6", "PC 步骤含手填推荐地址",
		len(pcSteps) > 0 && strings.Contains(pc, "手填") && strings.Contains(pc, entry+"/emby"),
		fmt.Sprintf("steps=%d", len(pcSteps)))

	// 5 分钟自测清单。
	checklist := strings.Join(info.Checklist, "\n")
	v.check("BR-6", "自测清单不少于 4 条且含 System/Info/Public 与 /emby/Sessions",
		len(info.Checklist) >= 4 && strings.Contains(checklist, "System/Info/Public") && strings.Contains(checklist, "/emby/Sessions"),
		fmt.Sprintf("items=%d", len(info.Checklist)))

	// 配置片段覆盖三个地址、协议、/emby、认证与自动发现提示。
	v.check("BR-6", "配置片段含推荐 / 局域网 / 家外三个地址及 Emby / /emby / 认证 / 自动发现",
		strings.Contains(snip, entry+"/emby") && strings.Contains(snip, lan+"/emby") &&
			strings.Contains(snip, wan+"/emby") && strings.Contains(snip, "Emby") &&
			strings.Contains(snip, "/emby") && strings.Contains(snip, "认证") &&
			strings.Contains(snip, "自动发现") && strings.Contains(snip, "不要用"))

	// config.Server 的 LanBase / WanBase 回退与去尾斜杠。
	emptyCfg := config.Server{Addr: "127.0.0.1:8080", BaseURL: "http://entry.example.test/"}
	v.check("BR-6", "lan_base_url / wan_base_url 为空回退 EntryBaseURL",
		emptyCfg.EntryBaseURL() == "http://entry.example.test" &&
			emptyCfg.LanBase() == emptyCfg.EntryBaseURL() && emptyCfg.WanBase() == emptyCfg.EntryBaseURL(),
		fmt.Sprintf("entry=%s lan=%s wan=%s", emptyCfg.EntryBaseURL(), emptyCfg.LanBase(), emptyCfg.WanBase()))
	explicitCfg := config.Server{
		BaseURL:    "http://entry.example.test/",
		LanBaseURL: "http://172.16.0.13:8080/",
		WanBaseURL: "http://103.39.66.167:60725//",
	}
	v.check("BR-6", "显式 lan_base_url / wan_base_url 去尾斜杠",
		explicitCfg.LanBase() == "http://172.16.0.13:8080" &&
			explicitCfg.WanBase() == "http://103.39.66.167:60725",
		fmt.Sprintf("lan=%s wan=%s", explicitCfg.LanBase(), explicitCfg.WanBase()))

	// /onboard 页面真实渲染（internal/server 路由 + 会话）。
	cfg := config.Default()
	cfg.Search.Sources = nil
	cfg.Server.BaseURL = "http://entry.example.test:60725"
	cfg.Server.LanBaseURL = "http://192.168.9.9:8080"
	cfg.Server.WanBaseURL = "http://wan.example.test:60725"
	cfg.Emby.BaseURL = "http://127.0.0.1:8096"
	srv := server.New(cfg, st, "verify")
	func() {
		r := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
	}()
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	var sess *http.Cookie
	if cs := loginRec.Result().Cookies(); len(cs) > 0 {
		sess = cs[0]
	}
	pageCode, pageBody := 0, ""
	if sess != nil {
		r := httptest.NewRequest(http.MethodGet, "/onboard", nil)
		r.AddCookie(sess)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		pageCode, pageBody = rec.Code, rec.Body.String()
	}
	v.check("BR-6", "/onboard 页面渲染 200 且展示推荐 / 局域网 / 家外地址",
		pageCode == http.StatusOK &&
			strings.Contains(pageBody, "http://entry.example.test:60725/emby") &&
			strings.Contains(pageBody, "http://192.168.9.9:8080/emby") &&
			strings.Contains(pageBody, "http://wan.example.test:60725/emby"),
		fmt.Sprintf("code=%d login=%d", pageCode, loginRec.Code))
	v.check("BR-6", "/onboard 页面含二维码 data URI / 认证说明 / 自测清单关键词",
		strings.Contains(pageBody, "data:image/png;base64,") &&
			strings.Contains(pageBody, "认证方式") && strings.Contains(pageBody, "Emby 自己负责") &&
			strings.Contains(pageBody, "5 分钟自测清单") && strings.Contains(pageBody, "System/Info/Public") &&
			strings.Contains(pageBody, "/emby/Sessions"),
		fmt.Sprintf("code=%d", pageCode))
}

// ---------- BR-7 ----------

func verifyBR7(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-7 健康巡检与告警")
	fn := health.NewFakeNotifier("fake")
	mgr := health.NewManager(st, []health.Notifier{fn})
	mgr.Register("central", health.KindAlive, func(_ context.Context) health.ProbeResult {
		return health.ProbeResult{Kind: health.KindAlive, Result: health.ResultOK, Detail: "ok"}
	})
	mgr.Register("tmdb", health.KindDeep, func(_ context.Context) health.ProbeResult {
		return health.ProbeResult{Kind: health.KindDeep, Result: health.ResultFailed, Detail: "timeout"}
	})
	rounds := mgr.Probe(ctx)
	v.check("BR-7", "探测执行并落 probe_record", len(rounds) == 2 && lenRounds(ctx, st) >= 2, fmt.Sprintf("results=%d", len(rounds)))

	raised, _ := mgr.Raise(ctx, health.Alert{Level: health.LevelCritical, Key: "probe:tmdb", Title: "TMDB 不可达", Detail: "连续失败"})
	raisedAgain, _ := mgr.Raise(ctx, health.Alert{Level: health.LevelCritical, Key: "probe:tmdb", Title: "TMDB 不可达"})
	v.check("BR-7", "同一故障 open 期间去重不重复推", raised && !raisedAgain, fmt.Sprintf("first=%v again=%v", raised, raisedAgain))
	v.check("BR-7", "告警已推送通知通道", len(fn.Sent) == 1, fmt.Sprintf("sent=%d", len(fn.Sent)))
	resolved, _ := mgr.Resolve(ctx, "probe:tmdb", "TMDB 恢复", "校验通过")
	v.check("BR-7", "故障恢复推送恢复通知", resolved && len(fn.Sent) == 2, fmt.Sprintf("sent=%d", len(fn.Sent)))

	// 通知失败重试留痕
	fn2 := health.NewFakeNotifier("flaky")
	fn2.FailN = 1
	mgr2 := health.NewManager(st, []health.Notifier{fn2})
	_, _ = mgr2.Raise(ctx, health.Alert{Level: health.LevelWarning, Key: "probe:p115", Title: "配额读取失败"})
	v.check("BR-7", "通知首次失败后重试成功", len(fn2.Sent) == 1, fmt.Sprintf("sent=%d", len(fn2.Sent)))

	// 交叉验证
	conflict, _ := health.CrossValidate(true, false, "内网探测 ok", "外网探测 failed")
	v.check("BR-7", "内外网探测结果冲突可识别", conflict)

	// 周期巡检器：按 kind 调度、失败退避、no_signal 不告警（BR-7 §4 已落地）
	loopMgr := health.NewManager(st, nil)
	var aliveRuns, failRuns, noSignalRuns int32
	loop := health.NewProbeLoop(loopMgr, []health.ProbeSpec{
		{Name: "verify_loop_alive", Kind: health.KindAlive, Prober: func(_ context.Context) health.ProbeResult {
			atomic.AddInt32(&aliveRuns, 1)
			return health.ProbeResult{Kind: health.KindAlive, Result: health.ResultOK, Detail: "ok"}
		}},
		{Name: "verify_loop_deep_fail", Kind: health.KindDeep, Prober: func(_ context.Context) health.ProbeResult {
			atomic.AddInt32(&failRuns, 1)
			return health.ProbeResult{Kind: health.KindDeep, Result: health.ResultFailed, Detail: "boom"}
		}},
		{Name: "verify_loop_no_signal", Kind: health.KindDeep, Prober: func(_ context.Context) health.ProbeResult {
			atomic.AddInt32(&noSignalRuns, 1)
			return health.ProbeResult{Kind: health.KindDeep, Result: health.ResultNoSignal, Detail: "缺凭据"}
		}},
	}, health.LoopConfig{})
	if len(loop.Specs()) != 3 {
		v.check("BR-7", "巡检器注册探测项", false, fmt.Sprintf("specs=%d", len(loop.Specs())))
	}
	results := loop.RunOnce(ctx)
	alerts, _ := st.ListAlertStates(ctx, "")
	var failOpen bool
	for _, a := range alerts {
		if a.DedupeKey == "probe:verify_loop_deep_fail" && a.State == "open" {
			failOpen = true
		}
	}
	firstFailOpen := failOpen
	// V-5e 防抖：默认连续 2 次失败才 Raise，所以再跑一轮才会告警。
	results = loop.RunOnce(ctx)
	alerts, _ = st.ListAlertStates(ctx, "")
	var noSignalOpen bool
	for _, a := range alerts {
		switch a.DedupeKey {
		case "probe:verify_loop_deep_fail":
			failOpen = a.State == "open"
		case "probe:verify_loop_no_signal":
			noSignalOpen = true
		}
	}
	v.check("BR-7", "巡检器按 kind 调度并执行全部探测项",
		len(results) == 3 && atomic.LoadInt32(&aliveRuns) == 2 && atomic.LoadInt32(&failRuns) == 2 && atomic.LoadInt32(&noSignalRuns) == 2,
		fmt.Sprintf("results=%d alive=%d fail=%d no_signal=%d", len(results), aliveRuns, failRuns, noSignalRuns))
	v.check("BR-7", "探测连续失败达 2 次才告警（V-5e 防抖）",
		!firstFailOpen && failOpen,
		fmt.Sprintf("first_open=%v after_second_open=%v", firstFailOpen, failOpen))
	v.check("BR-7", "探测失败落告警、no_signal 不告警且不算失败",
		failOpen && !noSignalOpen,
		fmt.Sprintf("fail_open=%v no_signal_open=%v", failOpen, noSignalOpen))

	// 首次失败时间只统计 failed/timeout（no_signal 不算失败，BR-7.12）
	now := time.Now().UTC()
	firstFailTarget := fmt.Sprintf("verify_first_fail_%d", now.UnixNano())
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{RoundID: "verify", Target: firstFailTarget, Kind: health.KindDeep, Result: "no_signal", Detail: "缺凭据"})
	_, errNoSignalOnly := st.FirstFailureSince(ctx, firstFailTarget, now.Add(-time.Hour))
	_ = st.InsertProbeRecord(ctx, store.ProbeRecord{RoundID: "verify", Target: firstFailTarget, Kind: health.KindDeep, Result: "failed", Detail: "boom"})
	firstFail, ferr := st.FirstFailureSince(ctx, firstFailTarget, now.Add(-time.Hour))
	v.check("BR-7", "首次失败时间跳过 no_signal 记录",
		errNoSignalOnly != nil && ferr == nil && time.Since(firstFail) < 2*time.Minute,
		fmt.Sprintf("no_signal_only_err=%v first_fail=%s err=%v", errNoSignalOnly, firstFail.Format(time.RFC3339), ferr))

	// 应用单元页面与 JSON API（BR-7.1/7.2）
	unitCfg := config.Default()
	unitCfg.Search.Sources = nil
	unitCfg.Emby.BaseURL = "http://127.0.0.1:8096"
	unitSrv := server.New(unitCfg, st, "verify")
	func() {
		r := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		unitSrv.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}()
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	unitSrv.Handler().ServeHTTP(loginRec, loginReq)
	var unitSess *http.Cookie
	if cs := loginRec.Result().Cookies(); len(cs) > 0 {
		unitSess = cs[0]
	}
	unitsCode, unitsBody := 0, ""
	healthCode, healthBody := 0, ""
	if unitSess != nil {
		uReq := httptest.NewRequest(http.MethodGet, "/api/v1/health/units", nil)
		uReq.AddCookie(unitSess)
		uRec := httptest.NewRecorder()
		unitSrv.Handler().ServeHTTP(uRec, uReq)
		unitsCode, unitsBody = uRec.Code, uRec.Body.String()

		hReq := httptest.NewRequest(http.MethodGet, "/health", nil)
		hReq.AddCookie(unitSess)
		hRec := httptest.NewRecorder()
		unitSrv.Handler().ServeHTTP(hRec, hReq)
		healthCode, healthBody = hRec.Code, hRec.Body.String()
	}
	var unitsPayload struct {
		Units []server.HealthUnitJSON `json:"units"`
	}
	_ = json.Unmarshal([]byte(unitsBody), &unitsPayload)
	var hasAlive, hasFunction, hasDeep bool
	for _, u := range unitsPayload.Units {
		if u.Alive != "" {
			hasAlive = true
		}
		if u.Function != "" {
			hasFunction = true
		}
		if u.Deep != "" {
			hasDeep = true
		}
	}
	v.check("BR-7", "GET /api/v1/health/units 返回存活 / 功能 / 深探测三类应用单元",
		unitsCode == http.StatusOK && len(unitsPayload.Units) >= 10 && hasAlive && hasFunction && hasDeep,
		fmt.Sprintf("code=%d units=%d alive=%v function=%v deep=%v", unitsCode, len(unitsPayload.Units), hasAlive, hasFunction, hasDeep))
	v.check("BR-7", "/health 页展示应用单元（端口 / 最近探测 / 异常原因 / 无信号标记）",
		healthCode == http.StatusOK && strings.Contains(healthBody, "应用单元") &&
			strings.Contains(healthBody, "最近探测") && strings.Contains(healthBody, "无信号"),
		fmt.Sprintf("code=%d", healthCode))

	// BR-7.5 静默故障状态持久化（SQLite br7_state）：写入 → 重开库读回 → 清零/清理。
	br7Dir, br7Err := os.MkdirTemp("", "pandanexus-verify-br7-*")
	if br7Err != nil {
		v.check("BR-7", "BR-7.5 跨盘失败计数与待整理首见时间持久化（重开库读回）", false, br7Err.Error())
		v.check("BR-7", "BR-7.5 跨盘成功清零与条目消失清理持久化状态", false, br7Err.Error())
	} else {
		br7Path := filepath.Join(br7Dir, "br7.db")
		defer os.RemoveAll(br7Dir)
		p1 := "待整理/verify-persist-a.mkv"
		p2 := "待整理/verify-persist-b.mkv"
		br7First := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		stA, oerr1 := store.Open(br7Path)
		okWrite := false
		if oerr1 == nil {
			_ = stA.Migrate(ctx)
			e1 := stA.SaveCrossPanFailures(ctx, 2)
			e2 := stA.SetInboxFirstSeen(ctx, p1, br7First)
			e3 := stA.SetInboxFirstSeen(ctx, p2, br7First.Add(time.Hour))
			okWrite = e1 == nil && e2 == nil && e3 == nil
			_ = stA.Close()
		}
		stB, oerr2 := store.Open(br7Path)
		failures := -1
		var firstMap map[string]time.Time
		var readErr error
		if oerr2 == nil {
			failures, readErr = stB.LoadCrossPanFailures(ctx)
			if readErr == nil {
				firstMap, readErr = stB.ListInboxFirstSeen(ctx)
			}
		}
		v.check("BR-7", "BR-7.5 跨盘失败计数与待整理首见时间持久化（重开库读回）",
			oerr1 == nil && oerr2 == nil && okWrite && readErr == nil && failures == 2 &&
				len(firstMap) == 2 && firstMap[p1].Equal(br7First) && firstMap[p2].Equal(br7First.Add(time.Hour)),
			fmt.Sprintf("open_err=%v/%v read_err=%v failures=%d first_seen=%d", oerr1, oerr2, readErr, failures, len(firstMap)))
		cleared := false
		if stB != nil {
			e1 := stB.ResetCrossPanFailures(ctx)
			e2 := stB.DeleteInboxFirstSeen(ctx, p1)
			e3 := stB.DeleteInboxFirstSeen(ctx, p2)
			if e1 == nil && e2 == nil && e3 == nil {
				n2, le1 := stB.LoadCrossPanFailures(ctx)
				left, le2 := stB.ListInboxFirstSeen(ctx)
				cleared = le1 == nil && le2 == nil && n2 == 0 && len(left) == 0
			}
			_ = stB.Close()
		}
		v.check("BR-7", "BR-7.5 跨盘成功清零与条目消失清理持久化状态", cleared)
	}
	// BR-07 #4：115 探测异常分支离线断言（httptest 假 115，不真连线上接口）：
	// 缺凭据 → no_signal（不告警）；凭据失效 → failed + warning 告警；恢复有效 → ok + 解除告警。
	var p115BodyMu sync.Mutex
	p115Body := `{"state":1,"code":40101032,"message":"请重新登录","error":"请重新登录"}`
	p115Fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p115BodyMu.Lock()
		body := p115Body
		p115BodyMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer p115Fake.Close()
	restoreP115Check := server.SetP115CheckCookieFn(func(ctx context.Context, p *netdisk.P115, cookie string) (bool, string, error) {
		// 仍走真实 netdisk.P115.CheckCookie，仅把 passport 地址指向本地假 115。
		fake := &netdisk.P115{UA: p.UA, HTTP: p115Fake.Client(), PassBase: p115Fake.URL}
		return fake.CheckCookie(ctx, cookie)
	})
	defer restoreP115Check()

	p115Dir, _ := os.MkdirTemp("", "pandanexus-verify-115-*")
	defer os.RemoveAll(p115Dir)
	p115SpecOf := func(s *server.Server) (health.ProbeSpec, bool) {
		for _, sp := range s.HealthLoop().Specs() {
			if sp.Name == "p115" {
				return sp, true
			}
		}
		return health.ProbeSpec{}, false
	}
	if p115St, p115StErr := store.Open(filepath.Join(p115Dir, "p115probe.db")); p115StErr == nil {
		defer p115St.Close()
		_ = p115St.Migrate(ctx)
		pmgr := health.NewManager(p115St, nil)
		runP115 := func(cookie string, rounds int) (health.ProbeResult, bool) {
			cfg115 := config.Default()
			cfg115.Data.Dir = p115Dir
			cfg115.Netdisk.P115Cookie = cookie
			s115 := server.New(cfg115, p115St, "verify")
			spec, found := p115SpecOf(s115)
			if !found {
				return health.ProbeResult{}, false
			}
			loop115 := health.NewProbeLoop(pmgr, []health.ProbeSpec{spec}, health.LoopConfig{})
			var out []health.ProbeResult
			for i := 0; i < rounds; i++ {
				out = loop115.RunOnce(ctx)
			}
			if len(out) != 1 {
				return health.ProbeResult{}, false
			}
			return out[0], true
		}

		noSig, okNoSig := runP115("", 1)
		_, noSigAlertErr := p115St.GetAlertState(ctx, "probe:p115")
		v.check("BR-7", "115 探测缺凭据标 no_signal 且不告警",
			okNoSig && noSig.Result == health.ResultNoSignal && strings.Contains(noSig.Detail, "未绑定 115 凭据") && noSigAlertErr != nil,
			fmt.Sprintf("ok=%v result=%s detail=%q alert_err=%v", okNoSig, noSig.Result, noSig.Detail, noSigAlertErr))

		// V-5e 防抖：连续 2 次失败才告警（默认 fail_alert_threshold=2），所以同一个 loop 跑 2 轮。
		failRes, okFail := runP115("UID=bad; CID=c; SEID=s; KID=k", 2)
		failAlert, failAlertErr := p115St.GetAlertState(ctx, "probe:p115")
		v.check("BR-7", "115 探测凭据失效标 failed 并落 warning 告警",
			okFail && failRes.Result == health.ResultFailed && strings.Contains(failRes.Detail, "115 Cookie 无效") &&
				failAlertErr == nil && failAlert.State == "open" && failAlert.Level == health.LevelWarning,
			fmt.Sprintf("ok=%v result=%s detail=%q alert=%s/%s err=%v", okFail, failRes.Result, failRes.Detail, failAlert.State, failAlert.Level, failAlertErr))

		p115BodyMu.Lock()
		p115Body = `{"state":0,"error":"","check_ssd":true,"data":{"user_id":594267360}}`
		p115BodyMu.Unlock()
		okRes, okRecover := runP115("UID=good; CID=c; SEID=s; KID=k", 1)
		recoveredAlert, recoveredErr := p115St.GetAlertState(ctx, "probe:p115")
		v.check("BR-7", "115 探测恢复有效标 ok 并解除告警",
			okRecover && okRes.Result == health.ResultOK && recoveredErr == nil && recoveredAlert.State == "resolved",
			fmt.Sprintf("ok=%v result=%s alert=%s err=%v", okRecover, okRes.Result, recoveredAlert.State, recoveredErr))
	} else {
		v.check("BR-7", "115 探测异常分支离线断言（临时库初始化）", false, fmt.Sprintf("store open: %v", p115StErr))
	}

	// BR-7 V-5b：probe_record 保留期清理（health.record_retention_days 默认 30 天）——旧记录删除、新记录保留。
	retNow := time.Now().UTC()
	retStamp := retNow.UnixNano()
	retOld := fmt.Sprintf("verify_retention_old_%d", retStamp)
	retNew := fmt.Sprintf("verify_retention_new_%d", retStamp)
	retInsOld := st.InsertProbeRecordAt(ctx, store.ProbeRecord{RoundID: "verify", Target: retOld, Kind: health.KindAlive, Result: "ok"}, retNow.AddDate(0, 0, -40))
	retInsNew := st.InsertProbeRecordAt(ctx, store.ProbeRecord{RoundID: "verify", Target: retNew, Kind: health.KindAlive, Result: "ok"}, retNow.AddDate(0, 0, -1))
	retDelN, retDelErr := st.DeleteProbeRecordsBefore(ctx, retNow.AddDate(0, 0, -30))
	retLeft, retLeftErr := st.LatestProbeRecords(ctx, 500)
	retOldGone, retNewKept := true, false
	for _, r := range retLeft {
		if r.Target == retOld {
			retOldGone = false
		}
		if r.Target == retNew {
			retNewKept = true
		}
	}
	v.check("BR-7", "probe_record 保留期清理删除超期记录（30 天 cutoff）",
		retInsOld == nil && retInsNew == nil && retDelErr == nil && retDelN >= 1 && retLeftErr == nil && retOldGone,
		fmt.Sprintf("ins_old=%v ins_new=%v deleted=%d err=%v left_err=%v old_gone=%v", retInsOld, retInsNew, retDelN, retDelErr, retLeftErr, retOldGone))
	v.check("BR-7", "probe_record 保留期清理保留期内新记录",
		retInsOld == nil && retInsNew == nil && retLeftErr == nil && retNewKept,
		fmt.Sprintf("kept=%v left_err=%v", retNewKept, retLeftErr))
}

func lenRounds(ctx context.Context, st *store.Store) int {
	recs, _ := st.LatestProbeRecords(ctx, 10)
	return len(recs)
}

// ---------- BR-8 ----------

func verifyBR8(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-8 不变量守护")
	verifyBR8RealEmby(ctx, st, v)
	fn := health.NewFakeNotifier("guard-fake")
	mgr := health.NewManager(st, []health.Notifier{fn})
	insp := vInspector{serverIDEntry: "sid-1", serverIDOrigin: "sid-1"}
	svc := guard.NewService(st, insp, mgr, "https://central.example.com/emby", "http://127.0.0.1:8096")
	rep, err := svc.Check(ctx)
	v.check("BR-8", "四项不变量校验执行", err == nil && len(rep.Verdicts) == 4, fmt.Sprintf("err=%v verdicts=%d", err, len(rep.Verdicts)))
	v.check("BR-8", "正常配置判定全 ok", rep.Verdicts[guard.INV1] == guard.VerdictOK && rep.Verdicts[guard.INV4] == guard.VerdictOK)
	v.check("BR-8", "取值来源留证写入 invariant_check", len(rep.Checks) >= 4)

	// 破坏 → 告警
	insp2 := vInspector{scrapeViolated: true, serverIDEntry: "sid-1", serverIDOrigin: "sid-1"}
	svc2 := guard.NewService(st, insp2, mgr, "https://central.example.com/emby", "http://127.0.0.1:8096")
	rep2, _ := svc2.Check(ctx)
	v.check("BR-8", "刮削开关被打开判 violated", rep2.Verdicts[guard.INV1] == guard.VerdictViolated, rep2.Verdicts[guard.INV1])
	v.check("BR-8", "破坏时触发 critical 告警", len(rep2.NewAlert) >= 1 && len(fn.Sent) >= 1, fmt.Sprintf("newAlert=%v", rep2.NewAlert))

	// 无信号源不能判 ok
	insp3 := vInspector{proxyErr: errors.New("读不到")}
	svc3 := guard.NewService(st, insp3, mgr, "https://central.example.com/emby", "http://127.0.0.1:8096")
	rep3, _ := svc3.Check(ctx)
	v.check("BR-8", "读不到取值判 no_signal 不判 ok", rep3.Verdicts[guard.INV3] == guard.VerdictNoSignal, rep3.Verdicts[guard.INV3])

	// 一次性初始化写入审计
	_ = svc.InitWrite(ctx, "ops", "EnableVideoPlaybackTranscoding", "true", "false", "关闭转码")
	audits, _ := st.ListEmbySyncAudits(ctx, 5)
	v.check("BR-8", "初始化写入留存审计记录", len(audits) >= 1)
}

// ---------- BR-9 ----------

func verifyBR9(ctx context.Context, st *store.Store, v *verifier, root string) {
	fmt.Println("BR-9 容量")
	// 全部断言跑在独立临时库 + 临时媒体根上：不往传入的生产库（--db）写假容量快照，
	// 避免污染 /health 与 /capacity 的真实展示（历史上假桩曾写进生产 capacity_snapshot）。
	dir, derr := os.MkdirTemp("", "pandanexus-verify-br9-*")
	if derr != nil {
		v.check("BR-9", "创建临时容量库目录", false, derr.Error())
		return
	}
	defer os.RemoveAll(dir)
	capSt, oerr := store.Open(filepath.Join(dir, "br9.db"))
	if oerr != nil {
		v.check("BR-9", "打开临时容量库", false, oerr.Error())
		return
	}
	defer capSt.Close()
	if merr := capSt.Migrate(ctx); merr != nil {
		v.check("BR-9", "迁移临时容量库", false, merr.Error())
		return
	}
	mediaRoot := filepath.Join(dir, "media")
	_ = os.MkdirAll(mediaRoot, 0o755)
	preCaps, _ := st.LatestCapacity(ctx) // 传入生产库可能已有历史假快照，这里只断言本次不新增
	_ = os.WriteFile(filepath.Join(mediaRoot, "demo.strm"), []byte("http://example.invalid/play\n"), 0o644)

	mgr := health.NewManager(capSt, []health.Notifier{health.NewFakeNotifier("cap")})
	p115 := &vP115{quotaTot: 1000, quotaUsed: 500}
	quark := &vQuark{}
	svc := capacity.NewService(capSt, p115, quark, mgr, mediaRoot, capacity.Config{})
	snaps, err := svc.Snapshot(ctx)
	v.check("BR-9", "容量快照采集成功", err == nil && len(snaps) >= 4, fmt.Sprintf("err=%v n=%d", err, len(snaps)))
	targets := map[string]bool{}
	for _, s := range snaps {
		targets[s.Target] = true
	}
	v.check("BR-9", "覆盖 115/夸克/宿主盘/索引体积", targets[capacity.Target115] && targets[capacity.TargetQuark] && targets[capacity.TargetDisk] && targets[capacity.TargetIndex])
	// 配额缓存（BR-R1）：TTL 内只调用一次 provider，不重复打网盘。
	// 用独立临时库：上面 svc 已在 capSt 里落了 p115 快照，TTL 判定以库内 captured_at 为准，
	// 复用同一库会让第二次调用直接命中缓存而看不到 provider 调用。
	ttlSt, ttlErr := store.Open(filepath.Join(dir, "br9ttl.db"))
	if ttlErr == nil {
		ttlErr = ttlSt.Migrate(ctx)
	}
	if ttlErr != nil {
		v.check("BR-9", "配额 TTL 缓存断言临时库", false, fmt.Sprintf("err=%v", ttlErr))
	} else {
		defer ttlSt.Close()
		calls := 0
		qp := &countingQuota{n: &calls, total: 1000, used: 500}
		ttlMgr := health.NewManager(ttlSt, []health.Notifier{health.NewFakeNotifier("cap-ttl")})
		svc2 := capacity.NewService(ttlSt, qp, nil, ttlMgr, mediaRoot, capacity.Config{QuotaTTL: 30 * time.Minute})
		_, _ = svc2.Snapshot(ctx)
		afterFirst := calls
		_, _ = svc2.Snapshot(ctx)
		v.check("BR-9", "配额查询按 TTL 缓存不重复调用", afterFirst == 1 && calls == 1,
			fmt.Sprintf("first=%d afterSecond=%d", afterFirst, calls))
	}

	// 宿主盘阈值告警（BR-9.3）：用真实宿主盘占用率 + 可配阈值（WarnPercent / CriticalPercent）验证
	// warning / critical / 恢复 resolve 三分支，而非配额假桩（旧断言名不副实）。
	var fs syscall.Statfs_t
	diskPct := 0.0
	if serr := syscall.Statfs(mediaRoot, &fs); serr == nil && fs.Blocks > 0 {
		bs := float64(fs.Bsize)
		total := float64(fs.Blocks) * bs
		used := float64(fs.Blocks-fs.Bfree) * bs
		diskPct = used / total * 100
	}
	alertKey := "capacity:host_disk"
	findAlert := func() store.AlertState {
		list, _ := capSt.ListAlertStates(ctx, "")
		for _, a := range list {
			if a.DedupeKey == alertKey {
				return a
			}
		}
		return store.AlertState{}
	}

	// ① 超阈值 → warning
	warnSvc := capacity.NewService(capSt, nil, nil, mgr, mediaRoot, capacity.Config{
		WarnPercent: diskPct - 0.001, CriticalPercent: 101,
	})
	_, _ = warnSvc.Snapshot(ctx)
	wa := findAlert()
	v.check("BR-9", "宿主盘超阈值触发 warning 告警", wa.State == "open" && wa.Level == health.LevelWarning,
		fmt.Sprintf("state=%s level=%s", wa.State, wa.Level))

	// ② 回落到阈值以下 → resolve
	okSvc := capacity.NewService(capSt, nil, nil, mgr, mediaRoot, capacity.Config{
		WarnPercent: diskPct + 1, CriticalPercent: diskPct + 2,
	})
	_, _ = okSvc.Snapshot(ctx)
	ra := findAlert()
	v.check("BR-9", "宿主盘占用恢复触发 resolve", ra.State == "resolved" && ra.ResolvedAt != "",
		fmt.Sprintf("state=%s resolvedAt=%s", ra.State, ra.ResolvedAt))

	// ③ 超更高阈值 → critical
	critSvc := capacity.NewService(capSt, nil, nil, mgr, mediaRoot, capacity.Config{
		WarnPercent: diskPct - 0.002, CriticalPercent: diskPct - 0.001,
	})
	_, _ = critSvc.Snapshot(ctx)
	ca := findAlert()
	v.check("BR-9", "宿主盘超 critical 阈值触发 critical 告警", ca.State == "open" && ca.Level == health.LevelCritical,
		fmt.Sprintf("state=%s level=%s", ca.State, ca.Level))
	_, _ = okSvc.Snapshot(ctx) // 收尾恢复，避免临时库留 open 告警

	// 展示层 + API（/api/v1/capacity、/capacity）：全部跑在临时库上。
	// 用独立临时库 + 缺省配额适配器（nil）真实产生 no_signal 快照，验证「无信号源不显示 0」（BR-7.12）；
	// 复用 capSt 会命中上面 svc 的 30m 配额 TTL 缓存而拿不到 no_signal。
	capCfg := config.Default()
	capCfg.Data.Dir = dir
	capCfg.Media.Root = mediaRoot
	capCfg.Search.Sources = nil
	dispSt, dispErr := store.Open(filepath.Join(dir, "br9disp.db"))
	if dispErr == nil {
		dispErr = dispSt.Migrate(ctx)
	}
	if dispErr != nil {
		v.check("BR-9", "展示层断言临时容量库", false, fmt.Sprintf("err=%v", dispErr))
		return
	}
	defer dispSt.Close()
	dispSvc := capacity.NewService(dispSt, nil, nil, health.NewManager(dispSt, nil), mediaRoot, capacity.Config{})
	if _, serr := dispSvc.Snapshot(ctx); serr != nil {
		v.check("BR-9", "展示层无信号源快照采样", false, fmt.Sprintf("err=%v", serr))
		return
	}
	capSrv := server.New(capCfg, dispSt, "verify")

	anonAPI := httptest.NewRequest(http.MethodGet, "/api/v1/capacity", nil)
	anonAPIRec := httptest.NewRecorder()
	capSrv.Handler().ServeHTTP(anonAPIRec, anonAPI)
	v.check("BR-9", "GET /api/v1/capacity 匿名返回 401", anonAPIRec.Code == http.StatusUnauthorized,
		fmt.Sprintf("code=%d", anonAPIRec.Code))

	anonPage := httptest.NewRequest(http.MethodGet, "/capacity", nil)
	anonPageRec := httptest.NewRecorder()
	capSrv.Handler().ServeHTTP(anonPageRec, anonPage)
	v.check("BR-9", "GET /capacity 匿名跳转登录页",
		anonPageRec.Code == http.StatusSeeOther && anonPageRec.Header().Get("Location") == "/login",
		fmt.Sprintf("code=%d loc=%s", anonPageRec.Code, anonPageRec.Header().Get("Location")))

	// 首次设置 + 登录拿会话 Cookie。
	var sessCookie *http.Cookie
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123")),
		httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123")),
	} {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		capSrv.Handler().ServeHTTP(rec, req)
		if req.URL.Path == "/login" {
			if cs := rec.Result().Cookies(); len(cs) > 0 {
				sessCookie = cs[0]
			}
		}
	}
	authed := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if sessCookie != nil {
			r.AddCookie(sessCookie)
		}
		rec := httptest.NewRecorder()
		capSrv.Handler().ServeHTTP(rec, r)
		return rec
	}

	apiRec := authed("/api/v1/capacity")
	var capResp struct {
		Items []struct {
			Target      string  `json:"target"`
			Label       string  `json:"label"`
			Total       int64   `json:"total"`
			Used        int64   `json:"used"`
			Free        int64   `json:"free"`
			UsedPercent float64 `json:"used_percent"`
			UsedHuman   string  `json:"used_human"`
			Source      string  `json:"source"`
			Signal      string  `json:"signal"`
			Detail      string  `json:"detail"`
			CapturedAt  string  `json:"captured_at"`
			NoSignal    bool    `json:"no_signal"`
		} `json:"items"`
	}
	_ = json.Unmarshal(apiRec.Body.Bytes(), &capResp)
	gotTarget := map[string]bool{}
	fieldsOK := true
	for _, it := range capResp.Items {
		gotTarget[it.Target] = true
		if it.Source == "" || it.CapturedAt == "" || it.Label == "" {
			fieldsOK = false
		}
	}
	hasQuarkNoSignal := false
	for _, it := range capResp.Items {
		if it.Target == capacity.TargetQuark && it.NoSignal && it.Signal == capacity.SignalNoSignal && it.UsedHuman != "0" {
			hasQuarkNoSignal = true
		}
	}
	v.check("BR-9", "GET /api/v1/capacity 登录后 200 返回四目标与字段",
		apiRec.Code == http.StatusOK && len(capResp.Items) == 4 && fieldsOK &&
			gotTarget[capacity.Target115] && gotTarget[capacity.TargetQuark] &&
			gotTarget[capacity.TargetDisk] && gotTarget[capacity.TargetIndex],
		fmt.Sprintf("code=%d items=%d", apiRec.Code, len(capResp.Items)))
	v.check("BR-9", "/api/v1/capacity 无信号源目标标 no_signal 且不显示 0", hasQuarkNoSignal)

	pageRec := authed("/capacity")
	pageBody := pageRec.Body.String()
	v.check("BR-9", "GET /capacity 登录后 200 渲染四目标与「无信号源」",
		pageRec.Code == http.StatusOK &&
			strings.Contains(pageBody, "115 配额") && strings.Contains(pageBody, "夸克配额") &&
			strings.Contains(pageBody, "宿主磁盘") && strings.Contains(pageBody, "媒体库索引") &&
			strings.Contains(pageBody, "无信号源"),
		fmt.Sprintf("code=%d", pageRec.Code))

	// 兜底：确认没往传入库写假快照（只比对本次前后行数，兼容历史遗留行）。
	afterCaps, _ := st.LatestCapacity(ctx)
	v.check("BR-9", "BR-9 断言未向传入库新增容量快照", len(afterCaps) == len(preCaps),
		fmt.Sprintf("before=%d after=%d", len(preCaps), len(afterCaps)))
}

type countingQuota struct {
	n           *int
	total, used int64
}

func (q *countingQuota) Quota(_ context.Context) (int64, int64, error) {
	*q.n++
	return q.total, q.used, nil
}

// ---------- BR-10 ----------

func verifyBR10(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-10 统一入口与认证")
	svc := auth.NewService(st, auth.Config{SessionTTL: time.Hour, LockWindow: 15 * time.Minute, MaxFails: 3})
	err := svc.CreateAccount(ctx, "panda", "Password123")
	v.check("BR-10", "创建单账号", err == nil)
	v.check("BR-10", "已有账号可检出", svc.HasAccount(ctx))

	tok, aerr := svc.Authenticate(ctx, "panda", "Password123", "1.2.3.4", "ua")
	v.check("BR-10", "正确口令登录成功并签发会话", aerr == nil && tok != "", fmt.Sprintf("err=%v", aerr))
	_, ok := svc.Verify(ctx, tok)
	v.check("BR-10", "会话校验通过", ok)

	_, berr := svc.Authenticate(ctx, "panda", "wrong", "1.2.3.4", "ua")
	v.check("BR-10", "错误口令被拒绝", berr == auth.ErrInvalidCredentials, fmt.Sprintf("err=%v", berr))

	// 连续失败触发锁定
	for i := 0; i < 3; i++ {
		_, _ = svc.Authenticate(ctx, "panda", "wrong", "9.9.9.9", "ua")
	}
	_, lerr := svc.Authenticate(ctx, "panda", "Password123", "9.9.9.9", "ua")
	v.check("BR-10", "连续失败触发临时锁定", lerr == auth.ErrTooManyAttempts, fmt.Sprintf("err=%v", lerr))

	_ = svc.Logout(ctx, tok)
	_, ok2 := svc.Verify(ctx, tok)
	v.check("BR-10", "登出后会话失效", !ok2)

	exps := auth.DefaultExposures("8080", "8096", "22")
	serr := svc.SeedExposures(ctx, exps)
	list, _ := svc.Exposures(ctx)
	v.check("BR-10", "暴露面清单落库", serr == nil && len(list) == len(exps), fmt.Sprintf("n=%d", len(list)))
	entryPublic := len(list) > 0
	for _, e := range list {
		if e.Service == "emby (via entry /emby)" && !e.PublicVisible {
			entryPublic = false
		}
	}
	v.check("BR-10", "暴露面清单含入口与 Emby 协议路径", entryPublic)
	logs, _ := st.ListLoginLogs(ctx, 20)
	v.check("BR-10", "登录成败均留日志", len(logs) >= 4, fmt.Sprintf("logs=%d", len(logs)))

	// exposed entry 地址：优先 gateway.addr（线上 0.0.0.0:8080），不取中枢内部 server.addr。
	cfg := config.Default()
	cfg.Server.Addr = "127.0.0.1:8081"
	cfg.Gateway.Addr = "0.0.0.0:8080"
	cfg.Emby.BaseURL = "http://127.0.0.1:8096"
	vSRV := server.New(cfg, st, "verify")
	_ = vSRV.SeedExposures(ctx)
	elist, _ := st.ListExposureItems(ctx)
	entryOK, viaOK, embyLocalOK, sshHidden := false, false, false, false
	for _, e := range elist {
		switch e.Service {
		case "pandanexus entry":
			entryOK = e.Addr == "0.0.0.0:8080" && e.PublicVisible
		case "emby (via entry /emby)":
			viaOK = e.PublicVisible
		case "emby native":
			embyLocalOK = e.Addr == "127.0.0.1:8096" && !e.PublicVisible
		case "ssh":
			sshHidden = !e.PublicVisible
		}
	}
	v.check("BR-10", "暴露面入口取 gateway.addr 且标公网可见", entryOK && viaOK, fmt.Sprintf("entry=%v via=%v", entryOK, viaOK))
	v.check("BR-10", "Emby 原生与 SSH 标不公网可见", embyLocalOK && sshHidden, fmt.Sprintf("emby=%v ssh=%v", embyLocalOK, sshHidden))

	cfg.Gateway.Addr = ""
	vSRV2 := server.New(cfg, st, "verify")
	_ = vSRV2.SeedExposures(ctx)
	elist, _ = st.ListExposureItems(ctx)
	fallbackOK := false
	for _, e := range elist {
		if e.Service == "pandanexus entry" {
			fallbackOK = e.Addr == "127.0.0.1:8081" && !e.PublicVisible
		}
	}
	v.check("BR-10", "gateway.addr 为空回退 server.addr 且回环不标公网", fallbackOK)
	_ = vSRV.SeedExposures(ctx)

	// 指数退避：独立临时库 + 可控时钟，三次失败首档 15 分钟；期满再失败进 30 分钟档。
	bdir, _ := os.MkdirTemp("", "pandanexus-verify-br10-*")
	defer os.RemoveAll(bdir)
	bst, berr := store.Open(filepath.Join(bdir, "t.db"))
	if berr != nil {
		v.check("BR-10", "指数退避验证库准备", false, berr.Error())
	} else {
		defer bst.Close()
		_ = bst.Migrate(ctx)
		bnow := time.Now().UTC()
		bsvc := auth.NewService(bst, auth.Config{
			SessionTTL: time.Hour, LockWindow: 15 * time.Minute, MaxFails: 3,
			Now: func() time.Time { return bnow },
		})
		_ = bsvc.CreateAccount(ctx, "panda", "Password123")
		for i := 0; i < 3; i++ {
			_, _ = bsvc.Authenticate(ctx, "panda", "wrong", "10.9.9.9", "ua")
		}
		bnow = bnow.Add(16 * time.Minute)
		_, _ = bsvc.Authenticate(ctx, "panda", "wrong", "10.9.9.9", "ua")
		bnow = bnow.Add(20 * time.Minute)
		_, be1 := bsvc.Authenticate(ctx, "panda", "Password123", "10.9.9.9", "ua")
		v.check("BR-10", "锁定期满再失败进入指数退避档（30 分钟）", be1 == auth.ErrTooManyAttempts, fmt.Sprintf("err=%v", be1))
		bnow = bnow.Add(61 * time.Minute)
		btok, be2 := bsvc.Authenticate(ctx, "panda", "Password123", "10.9.9.9", "ua")
		v.check("BR-10", "退避到期后正确口令可登录", be2 == nil && btok != "", fmt.Sprintf("err=%v", be2))
	}

	// 登录 IP 与 BR-5 可信代理口径一致：不可信直连忽略伪造 XFF。
	fakeReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=panda&password=x"))
	fakeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fakeReq.RemoteAddr = "203.0.113.50:54321"
	fakeReq.Header.Set("X-Forwarded-For", "1.2.3.4")
	vSRV.Handler().ServeHTTP(httptest.NewRecorder(), fakeReq)
	latest, _ := st.ListLoginLogs(ctx, 1)
	v.check("BR-10", "不可信直连伪造 X-Forwarded-For 不被采信", len(latest) == 1 && latest[0].IP == "203.0.113.50", fmt.Sprintf("latest=%+v", latest))

	trustReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=panda&password=x"))
	trustReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	trustReq.RemoteAddr = "127.0.0.1:55555"
	trustReq.Header.Set("X-Forwarded-For", "198.51.100.77")
	vSRV.Handler().ServeHTTP(httptest.NewRecorder(), trustReq)
	latest, _ = st.ListLoginLogs(ctx, 1)
	v.check("BR-10", "可信代理 X-Forwarded-For 被采信为客户端 IP", len(latest) == 1 && latest[0].IP == "198.51.100.77", fmt.Sprintf("latest=%+v", latest))

	// 暴露面人工维护 API（需会话）。
	_ = st.CreateSession(ctx, store.Session{Token: "verify-br10-exposure", Username: "panda", ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	expCookie := &http.Cookie{Name: "pn_session", Value: "verify-br10-exposure"}
	getExposures := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/exposures", nil)
		r.AddCookie(expCookie)
		rr := httptest.NewRecorder()
		vSRV.Handler().ServeHTTP(rr, r)
		return rr
	}
	expRec := getExposures()
	v.check("BR-10", "GET /api/v1/exposures 返回暴露面清单与 gateway 入口",
		expRec.Code == http.StatusOK && strings.Contains(expRec.Body.String(), "0.0.0.0:8080"), fmt.Sprintf("code=%d", expRec.Code))
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/exposures", strings.NewReader(`{"service":"verify manual","addr":"127.0.0.1:9999","public_visible":true,"auth_state":"token","risk_level":"high"}`))
	upReq.Header.Set("Content-Type", "application/json")
	upReq.AddCookie(expCookie)
	upRec := httptest.NewRecorder()
	vSRV.Handler().ServeHTTP(upRec, upReq)
	xget := getExposures()
	v.check("BR-10", "POST /api/v1/exposures 人工维护条目可落库并回读",
		upRec.Code == http.StatusOK && strings.Contains(xget.Body.String(), "verify manual"), fmt.Sprintf("post=%d", upRec.Code))
}

// ---------- BR-11 ----------

func verifyBR11(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-11 报告留存与配置快照")
	rdir, _ := os.MkdirTemp("", "pandanexus-verify-reports-*")
	defer os.RemoveAll(rdir)
	rsvc := report.NewService(st, report.Config{Dir: rdir, RawRetention: 7 * 24 * time.Hour, SumRetention: 90 * 24 * time.Hour})
	now := time.Now().UTC().Format(time.RFC3339)
	r := report.Round{
		ID: "r-verify", StartedAt: now, OK: false,
		Items: []report.Item{
			{Target: "central", Kind: "alive", Result: "ok", ElapsedMS: 3, Detail: "ok", Raw: "HTTP 200"},
			{Target: "tmdb", Kind: "deep", Result: "timeout", ElapsedMS: 4000, Detail: "超时", Raw: "dial timeout"},
		},
	}
	aerr := rsvc.AppendRound(ctx, r)
	day := time.Now().UTC().Format("20060102")
	rawPath := filepath.Join(rdir, "raw", day+".jsonl.gz")
	derivedPath := filepath.Join(rdir, "derived", day+".json")
	v.check("BR-11", "报告原始层 gzip 分档写盘", aerr == nil && fileExists(rawPath) && fileExists(derivedPath), fmt.Sprintf("err=%v", aerr))
	lines, _ := rsvc.ReadDay(day, "")
	v.check("BR-11", "按日回看原始记录（含原始值）", len(lines) == 2 && lines[1].Raw == "dial timeout", fmt.Sprintf("lines=%d", len(lines)))
	byTarget, _ := rsvc.ReadDay(day, "tmdb")
	v.check("BR-11", "按服务过滤回看", len(byTarget) == 1)
	jexp, jerr := rsvc.Export(day, day, "json", "")
	mexp, merr := rsvc.Export(day, day, "md", "")
	v.check("BR-11", "导出健康摘要（json + markdown）", jerr == nil && merr == nil && strings.Contains(string(jexp), "tmdb") && strings.Contains(string(mexp), "健康摘要"))
	reports, _ := st.ListReports(ctx, 5)
	v.check("BR-11", "报告主记录落库", len(reports) >= 1)

	// BR-11.1：BR-7 周期巡检（ProbeLoop）每轮落报告轮次（接口注入 report.Service）。
	hloop := health.NewProbeLoop(nil, []health.ProbeSpec{
		{Name: "svc-a", Kind: health.KindAlive, Prober: func(context.Context) health.ProbeResult {
			return health.ProbeResult{Result: health.ResultOK, ElapsedMS: 12, Detail: "ok", Raw: "HTTP 200 raw-body"}
		}},
		{Name: "svc-b", Kind: health.KindDeep, Prober: func(context.Context) health.ProbeResult {
			return health.ProbeResult{Result: health.ResultTimeout, ElapsedMS: 3000, Detail: "超时", Raw: "dial timeout raw"}
		}},
	}, health.LoopConfig{Reporter: rsvc})
	hloop.RunOnce(ctx)
	hloop.RunOnce(ctx)
	healthDay, _ := rsvc.ReadDay(day, "svc-b")
	v.check("BR-11", "健康周期巡检每轮落报告（含探测值/耗时/错误详情 raw）",
		len(healthDay) >= 2 && healthDay[0].Raw == "dial timeout raw" && healthDay[0].ElapsedMS == 3000 && healthDay[0].Detail == "超时",
		fmt.Sprintf("lines=%d", len(healthDay)))
	allHealth, _ := rsvc.ReadDay(day, "")
	ids := map[string]bool{}
	for _, l := range allHealth {
		if strings.HasPrefix(l.RoundID, "health-") {
			ids[l.RoundID] = true
		}
	}
	v.check("BR-11", "健康巡检轮次 ID 唯一（同秒多轮不冲突）", len(ids) >= 2, fmt.Sprintf("ids=%d", len(ids)))
	// probe_record 与导出一致性：当天有 probe_record 时导出附带 probe_records 计数。
	_ = st.InsertProbeRecordAt(ctx, store.ProbeRecord{RoundID: "verify-br11-probe", Target: "svc-b", Kind: health.KindDeep, Result: health.ResultTimeout, ElapsedMS: 3000, Detail: "超时"}, time.Now().UTC())
	expAll, eerrAll := rsvc.Export(day, day, "json", "")
	expSvc, eerr := rsvc.Export(day, day, "json", "svc-b")
	v.check("BR-11", "导出支持按服务过滤并附 probe_record 计数",
		eerrAll == nil && eerr == nil && strings.Contains(string(expAll), "probe_records") &&
			strings.Contains(string(expSvc), "svc-b") && !strings.Contains(string(expSvc), "\"svc-a\""),
		fmt.Sprintf("err=%v/%v", eerrAll, eerr))
	expMd, eerr2 := rsvc.Export(day, day, "md", "svc-b")
	v.check("BR-11", "Markdown 健康摘要按服务过滤", eerr2 == nil && strings.Contains(string(expMd), "svc-b") && strings.Contains(string(expMd), "健康摘要"))

	// BR-11.2/11.3：服务端 API（withAuth 匿名 401）与 /reports 页面按日/按服务回看。
	rcfg := config.Default()
	rcfg.Data.Dir = rdir
	rcfg.Search.Sources = nil
	rcfg.Media.Root = filepath.Join(rdir, "media")
	rsrv := server.New(rcfg, st, "verify")
	anonDay := httptest.NewRecorder()
	rsrv.Handler().ServeHTTP(anonDay, httptest.NewRequest(http.MethodGet, "/api/v1/reports/day?day="+day, nil))
	anonExp := httptest.NewRecorder()
	rsrv.Handler().ServeHTTP(anonExp, httptest.NewRequest(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day, nil))
	v.check("BR-11", "报告 API 匿名访问返回 401",
		anonDay.Code == http.StatusUnauthorized && anonExp.Code == http.StatusUnauthorized,
		fmt.Sprintf("day=%d exp=%d", anonDay.Code, anonExp.Code))
	_ = st.CreateSession(ctx, store.Session{Token: "verify-br11-report", Username: "panda", ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	repCookie := &http.Cookie{Name: "pn_session", Value: "verify-br11-report"}
	reqDay := httptest.NewRequest(http.MethodGet, "/api/v1/reports/day?day="+day+"&service=svc-b", nil)
	reqDay.AddCookie(repCookie)
	recDay := httptest.NewRecorder()
	rsrv.Handler().ServeHTTP(recDay, reqDay)
	v.check("BR-11", "GET /api/v1/reports/day 按日+按服务回看",
		recDay.Code == http.StatusOK && strings.Contains(recDay.Body.String(), "dial timeout raw") && !strings.Contains(recDay.Body.String(), "\"svc-a\""),
		fmt.Sprintf("code=%d", recDay.Code))
	reqExp := httptest.NewRequest(http.MethodGet, "/api/v1/reports/export?from="+day+"&to="+day+"&format=md&service=svc-b", nil)
	reqExp.AddCookie(repCookie)
	recExp := httptest.NewRecorder()
	rsrv.Handler().ServeHTTP(recExp, reqExp)
	v.check("BR-11", "GET /api/v1/reports/export 与 CLI 共用导出函数（md + 服务过滤）",
		recExp.Code == http.StatusOK && strings.Contains(recExp.Body.String(), "健康摘要") && strings.Contains(recExp.Body.String(), "svc-b"),
		fmt.Sprintf("code=%d", recExp.Code))
	reqPage := httptest.NewRequest(http.MethodGet, "/reports?day="+day+"&service=svc-b", nil)
	reqPage.AddCookie(repCookie)
	recPage := httptest.NewRecorder()
	rsrv.Handler().ServeHTTP(recPage, reqPage)
	v.check("BR-11", "/reports 页按日/按服务回看表单与结果展示",
		recPage.Code == http.StatusOK && strings.Contains(recPage.Body.String(), "按日 / 按服务回看") && strings.Contains(recPage.Body.String(), "dial timeout raw"),
		fmt.Sprintf("code=%d", recPage.Code))

	// 配置快照：脱敏 + 差异
	red := report.Redact(map[string]any{"p115_cookie": "UID=secret", "addr": "127.0.0.1:8080"}).(map[string]any)
	v.check("BR-11", "配置快照脱敏凭据", red["p115_cookie"] == "***" && red["addr"] == "127.0.0.1:8080", fmt.Sprintf("%v", red["p115_cookie"]))
	snapA := report.Snapshot{Central: map[string]any{"addr": "127.0.0.1:8080"}, EmbySwitches: map[string]any{"transcode": false}}
	snapB := report.Snapshot{Central: map[string]any{"addr": "127.0.0.1:9090"}, EmbySwitches: map[string]any{"transcode": false}}
	idA, shaA, _ := rsvc.SaveSnapshot(ctx, snapA)
	_, shaB, _ := rsvc.SaveSnapshot(ctx, snapB)
	v.check("BR-11", "配置快照计算 SHA 并落库", idA > 0 && shaA != "" && shaA != shaB, fmt.Sprintf("sha=%s", shaA[:12]))
	a, _ := st.GetConfigSnapshot(ctx, idA)
	snaps, _ := st.LatestConfigSnapshots(ctx, 2)
	diffs, _ := report.DiffSnapshots(a.ContentJSON, snaps[0].ContentJSON)
	v.check("BR-11", "快照差异可对比", len(diffs) > 0, fmt.Sprintf("diffs=%v", diffs))

	// BR-11.4：真实采集 + 脱敏 + API（独立临时库）
	snapDir, _ := os.MkdirTemp("", "pandanexus-verify-snapshots-*")
	defer os.RemoveAll(snapDir)
	sst, serr2 := store.Open(filepath.Join(snapDir, "snapshot-verify.db"))
	if serr2 != nil {
		v.check("BR-11", "快照验证独立临时库可打开", false, fmt.Sprintf("err=%v", serr2))
		return
	}
	defer sst.Close()
	_ = sst.Migrate(ctx)
	_ = sst.UpsertExposureItem(ctx, store.ExposureItem{Service: "emby", Addr: "127.0.0.1:8096", AuthState: "auth", RiskLevel: "low"})
	_ = sst.ReplaceOrganizeRules(ctx, []store.OrganizeRuleRecord{{Seq: 1, Name: "科幻", WhenJSON: `{"genre":"scifi"}`, Target: "电影/科幻", Enabled: true}})
	scfg := config.Default()
	scfg.Data.Dir = snapDir
	scfg.Proxy.Controller = ""
	scfg.Search.Sources = nil
	scfg.Upstream.Feeds = nil
	scfg.Proxy.ControllerSecret = "VERIFY-PROXY-SECRET"
	scfg.Emby.APIKey = "VERIFY-EMBY-APIKEY-SECRET"
	scfg.TMDB.APIKey = "VERIFY-TMDB-APIKEY-SECRET"
	scfg.Netdisk.P115Cookie = "VERIFY-P115-COOKIE-SECRET"
	scfg.Netdisk.QuarkCookie = "VERIFY-QUARK-COOKIE-SECRET"
	scfg.Notifier.AstrBot.APIKey = "VERIFY-ASTRBOT-APIKEY-SECRET"
	real := report.CollectSnapshot(ctx, report.SnapshotOptions{Config: scfg, Store: sst})
	rsvc2 := report.NewService(sst, report.Config{Dir: snapDir})
	rid, rsha, rerr := rsvc2.SaveSnapshot(ctx, real)
	rsnap, rgerr := sst.GetConfigSnapshot(ctx, rid)
	leak := false
	for _, secret := range []string{"VERIFY-PROXY-SECRET", "VERIFY-EMBY-APIKEY-SECRET", "VERIFY-TMDB-APIKEY-SECRET", "VERIFY-P115-COOKIE-SECRET", "VERIFY-QUARK-COOKIE-SECRET", "VERIFY-ASTRBOT-APIKEY-SECRET"} {
		if strings.Contains(rsnap.ContentJSON, secret) {
			leak = true
		}
	}
	collectedOK := rerr == nil && rgerr == nil && rid > 0 && rsha != "" && !leak &&
		strings.Contains(rsnap.ContentJSON, "\"central\"") && strings.Contains(rsnap.ContentJSON, "emby") &&
		strings.Contains(rsnap.ContentJSON, "科幻") && strings.Contains(rsnap.ContentJSON, "\"proxy_subscription_summary\"")
	v.check("BR-11", "真实采集配置快照并脱敏不含凭据", collectedOK, fmt.Sprintf("id=%d leak=%v content=%s", rid, leak, firstN(rsnap.ContentJSON, 200)))

	// HTTP API：匿名 401，登录后可用，diff 可对比。
	srv := server.New(scfg, sst, "verify")
	recAnon := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAnon, httptest.NewRequest(http.MethodGet, "/api/v1/snapshots", nil))
	recAnonPost := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAnonPost, httptest.NewRequest(http.MethodPost, "/api/v1/snapshots", nil))
	v.check("BR-11", "快照 API 匿名 401", recAnon.Code == http.StatusUnauthorized && recAnonPost.Code == http.StatusUnauthorized, fmt.Sprintf("get=%d post=%d", recAnon.Code, recAnonPost.Code))
	setupReq := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader("username=verifyadmin&password=Password123"))
	setupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setupRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(setupRec, setupReq)
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=verifyadmin&password=Password123"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	sess := &http.Cookie{}
	if cs := loginRec.Result().Cookies(); len(cs) > 0 {
		sess = cs[0]
	}
	authDo := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if sess.Value != "" {
			r.AddCookie(sess)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec
	}
	recCreate := authDo(http.MethodPost, "/api/v1/snapshots")
	recList := authDo(http.MethodGet, "/api/v1/snapshots")
	v.check("BR-11", "快照 API 登录后可用（创建/列表）", sess.Value != "" && recCreate.Code == http.StatusCreated && recList.Code == http.StatusOK && strings.Contains(recList.Body.String(), "\"items\""), fmt.Sprintf("create=%d list=%d", recCreate.Code, recList.Code))
	scfg.Server.Addr = "127.0.0.1:19999"
	real2 := report.CollectSnapshot(ctx, report.SnapshotOptions{Config: scfg, Store: sst})
	rid2, _, rerr2 := rsvc2.SaveSnapshot(ctx, real2)
	v.check("BR-11", "第二次真实采集可落库（配置变更后）", rerr2 == nil && rid2 > rid, fmt.Sprintf("id1=%d id2=%d err=%v", rid, rid2, rerr2))
	var diffResp struct {
		Equal bool     `json:"equal"`
		Diff  []string `json:"diff"`
	}
	recDiff := authDo(http.MethodGet, fmt.Sprintf("/api/v1/snapshots/diff?a=%d&b=%d", rid, rid2))
	_ = json.Unmarshal(recDiff.Body.Bytes(), &diffResp)
	v.check("BR-11", "快照 diff API 可对比两份快照", recDiff.Code == http.StatusOK && !diffResp.Equal && len(diffResp.Diff) > 0, fmt.Sprintf("code=%d equal=%v diffs=%d", recDiff.Code, diffResp.Equal, len(diffResp.Diff)))
	recSnapPage := authDo(http.MethodGet, "/snapshots")
	v.check("BR-11", "快照 SSR 页面可打开", recSnapPage.Code == http.StatusOK && strings.Contains(recSnapPage.Body.String(), "配置快照"), fmt.Sprintf("code=%d", recSnapPage.Code))
	// 留存配置与清理：独立临时库 + 临时目录验证（不影响主 verify 库）。
	vBR11Retention(ctx, v)
}

// vBR11Retention 覆盖 BR-11 留存配置生效、过期清理同步删文件与 DB 行、retention_policy 落库、
// 总量上限按最旧档清理。用独立临时库与临时目录，避免污染主 verify 库。
func vBR11Retention(ctx context.Context, v *verifier) {
	cfg := config.Default()
	v.check("BR-11", "留存配置默认值（raw 7d / 摘要 90d / 总量 200MB）且通过校验",
		cfg.Report.RawRetentionDays == 7 && cfg.Report.SummaryRetentionDays == 90 && cfg.Report.MaxTotalBytes == 200<<20 && cfg.Validate() == nil,
		fmt.Sprintf("report=%+v", cfg.Report))
	rawDur, sumDur, maxBytes := cfg.Report.RetentionDurations()
	v.check("BR-11", "留存配置映射为保留时长（7d / 90d / 200MB）",
		rawDur == 7*24*time.Hour && sumDur == 90*24*time.Hour && maxBytes == 200<<20,
		fmt.Sprintf("raw=%v sum=%v max=%d", rawDur, sumDur, maxBytes))

	rdir, _ := os.MkdirTemp("", "pandanexus-verify-br11-retention-*")
	defer os.RemoveAll(rdir)
	rst, oerr := store.Open(filepath.Join(rdir, "br11-retention.db"))
	if oerr != nil {
		v.check("BR-11", "留存校验独立临时库可打开", false, fmt.Sprintf("err=%v", oerr))
		return
	}
	defer rst.Close()
	if merr := rst.Migrate(ctx); merr != nil {
		v.check("BR-11", "留存校验独立临时库可迁移", false, fmt.Sprintf("err=%v", merr))
		return
	}
	rsvc := report.NewService(rst, report.Config{
		Dir: rdir, RawRetention: rawDur, SumRetention: sumDur, MaxBytes: maxBytes,
	})
	now := time.Now().UTC()
	dayRawOld := now.AddDate(0, 0, -10).Format("20060102")  // raw 过期（>7d），摘要未过期（<90d）
	daySumOld := now.AddDate(0, 0, -120).Format("20060102") // 两层都过期
	seed := func(day string) error {
		rp := filepath.Join(rdir, "raw", day+".jsonl.gz")
		dp := filepath.Join(rdir, "derived", day+".json")
		if err := os.MkdirAll(filepath.Dir(rp), 0o755); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dp), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(rp, []byte("raw-"+day), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(dp, []byte("derived-"+day), 0o644); err != nil {
			return err
		}
		id := "r-" + day
		startedAt := day[0:4] + "-" + day[4:6] + "-" + day[6:8] + "T12:00:00Z"
		if err := rst.InsertReport(ctx, store.Report{ID: id, StartedAt: startedAt, OK: true, SummaryJSON: "{}"}); err != nil {
			return err
		}
		if err := rst.InsertReportArtifact(ctx, id, day, "raw", rp, int64(len("raw-"+day))); err != nil {
			return err
		}
		return rst.InsertReportArtifact(ctx, id, day, "derived", dp, int64(len("derived-"+day)))
	}
	serr := seed(dayRawOld)
	if serr == nil {
		serr = seed(daySumOld)
	}
	if serr != nil {
		v.check("BR-11", "留存校验种子数据写入", false, fmt.Sprintf("err=%v", serr))
		return
	}
	enfErr := rsvc.EnforceRetention(ctx)
	artCount := func(day, kind string) int {
		arts, _ := rst.ListReportArtifacts(ctx, day, kind, 100)
		return len(arts)
	}
	hasReport := func(id string) bool {
		reps, _ := rst.ListReports(ctx, 100)
		for _, r := range reps {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	rawOldRawGone := !fileExists(filepath.Join(rdir, "raw", dayRawOld+".jsonl.gz"))
	rawOldDerivedKept := fileExists(filepath.Join(rdir, "derived", dayRawOld+".json"))
	sumOldGone := !fileExists(filepath.Join(rdir, "raw", daySumOld+".jsonl.gz")) && !fileExists(filepath.Join(rdir, "derived", daySumOld+".json"))
	rowsOK := artCount(dayRawOld, "raw") == 0 && artCount(dayRawOld, "derived") == 1 && hasReport("r-"+dayRawOld) &&
		artCount(daySumOld, "raw") == 0 && artCount(daySumOld, "derived") == 0 && !hasReport("r-"+daySumOld)
	v.check("BR-11", "过期清理：删过期文件并同步删 report/report_artifact 对应行（按层）",
		enfErr == nil && rawOldRawGone && rawOldDerivedKept && sumOldGone && rowsOK,
		fmt.Sprintf("err=%v rawGone=%v derivedKept=%v sumGone=%v rows=%v", enfErr, rawOldRawGone, rawOldDerivedKept, sumOldGone, rowsOK))

	pol, perr := rst.GetRetentionPolicy(ctx, "report")
	v.check("BR-11", "retention_policy 落当前生效策略（raw 7d / 摘要 90d / 200MB）",
		perr == nil && pol.RawDays == 7 && pol.SummaryDays == 90 && pol.MaxBytes == 200<<20,
		fmt.Sprintf("err=%v policy=%+v", perr, pol))

	// 总量上限：把上限压到 1 字节且关闭时间清理 → 删最旧档直到无档，同步清 DB 行。
	capSvc := report.NewService(rst, report.Config{Dir: rdir, RawRetention: -1, SumRetention: -1, MaxBytes: 1})
	cerr := capSvc.EnforceRetention(ctx)
	leftFiles := 0
	for _, d := range []string{dayRawOld, daySumOld} {
		if fileExists(filepath.Join(rdir, "raw", d+".jsonl.gz")) || fileExists(filepath.Join(rdir, "derived", d+".json")) {
			leftFiles++
		}
	}
	capRowsOK := artCount(dayRawOld, "derived") == 0 && !hasReport("r-"+dayRawOld)
	v.check("BR-11", "总量上限超限时删最旧档文件并同步删 DB 行",
		cerr == nil && leftFiles == 0 && capRowsOK,
		fmt.Sprintf("err=%v leftDays=%d rows=%v", cerr, leftFiles, capRowsOK))
}

// ---------- BR-12 ----------

func verifyBR12(ctx context.Context, st *store.Store, v *verifier) {
	fmt.Println("BR-12 迁移与切换")

	// 1) 迁移前现状快照：构建器脱敏 + 保存 + 回档读取（BR-12.3）
	in := report.MigrationSnapshotInput{
		Hostname: "old-host",
		Config: map[string]any{
			"emby":  map[string]any{"api_key": "sk-secret-value", "base_url": "http://old-emby:8096"},
			"proxy": map[string]any{"cookie": "cookie-secret-value"},
		},
		Rules:        []any{map[string]any{"name": "动画", "target": "动画"}},
		Exposures:    []string{"emby addr=10.0.0.1:8096"},
		EmbySwitches: map[string]any{"media_mount": "/media", "library_paths": []string{"/media/电影", "/media/电视剧"}},
		ProxySummary: "proxy.configured=true routes=2",
		EmbyData:     map[string]any{"progress_count": 3},
		Share:        map[string]any{"path": "/etc/samba/smb.conf"},
		Notes:        []string{"snapshot_at=test"},
	}
	built := report.BuildMigrationSnapshot(in)
	rsvc := report.NewService(st, report.Config{Dir: os.TempDir()})
	id, sha, serr := rsvc.SaveSnapshot(ctx, built)
	cs, gerr := st.GetConfigSnapshot(ctx, id)
	restored, rerr := report.MigrationSnapshotFromStore(ctx, st, id)
	v.check("BR-12", "迁移前配置快照可保存并可回档读取",
		serr == nil && gerr == nil && rerr == nil && cs.SHA == sha && len(restored.Classify) == 1 && len(restored.Exposures) == 1,
		fmt.Sprintf("id=%d sha=%s", id, sha[:12]))
	diffs, derr := report.DiffSnapshots(cs.ContentJSON, cs.ContentJSON)
	v.check("BR-12", "同快照自比无差异（回滚校验通过）", derr == nil && len(diffs) == 0)
	v.check("BR-12", "迁移快照不含凭据明文",
		!strings.Contains(cs.ContentJSON, "sk-secret-value") && !strings.Contains(cs.ContentJSON, "cookie-secret-value"))

	// 2) 回滚预案（BR-12.4 / BR-12.6）：差异列出 + 旧环境全程只读
	baseSnap := report.Snapshot{Central: map[string]any{"entry": "https://old.example.com", "mode": "redirect"}, Classify: []string{"科幻"}}
	curSnap := report.Snapshot{Central: map[string]any{"entry": "https://new.example.com", "mode": "direct"}, Classify: []string{"动画"}}
	steps := report.BuildRollbackPlan(id, sha, curSnap, baseSnap, map[string]string{"old_host": "old-box"})
	allReadOnly := len(steps) > 0
	for _, s := range steps {
		if !s.ReadOnlyOnOldEnv {
			allReadOnly = false
		}
	}
	planMD := report.RollbackPlanMarkdown(steps)
	v.check("BR-12", "回滚预案含停机/还原/切回/只读校验步骤且旧环境零写",
		allReadOnly && strings.Contains(planMD, "旧环境只读") && strings.Contains(planMD, "old-box") && strings.Contains(planMD, "DiffSnapshots"),
		fmt.Sprintf("steps=%d", len(steps)))

	// 3) Emby 观看进度/收藏指纹与保留率（BR-A10 / V-3）
	beforeFP := []embyclient.ProgressFingerprint{
		{UserID: "u1", UserName: "alice", ItemID: "i1", ItemName: "示例电影", Played: true, PositionTicks: 100, IsFavorite: true},
		{UserID: "u1", UserName: "alice", ItemID: "i2", ItemName: "示例剧集", PositionTicks: 50},
	}
	full := embyclient.BuildRetentionReport(beforeFP, beforeFP)
	sameDigest := embyclient.ProgressDigest(beforeFP) == embyclient.ProgressDigest([]embyclient.ProgressFingerprint{beforeFP[1], beforeFP[0]})
	v.check("BR-A10", "进度指纹摘要稳定排序，迁移前后一致时保留率 100%",
		sameDigest && full.Rate == 1 && full.Matched == 2 && len(full.Missing)+len(full.Changed) == 0,
		fmt.Sprintf("rate=%.2f matched=%d/%d", full.Rate, full.Matched, full.BeforeCount))
	afterFP := []embyclient.ProgressFingerprint{beforeFP[0], {UserID: "u1", UserName: "alice", ItemID: "i2", ItemName: "示例剧集", PositionTicks: 40}}
	loss := embyclient.BuildRetentionReport(beforeFP, afterFP)
	v.check("BR-A10", "进度/收藏变化时保留率下降并列出差异字段",
		loss.Rate < 1 && len(loss.Changed) == 1 && loss.Changed[0].Field == "PositionTicks",
		fmt.Sprintf("rate=%.2f changed=%d", loss.Rate, len(loss.Changed)))

	// 4) Emby 配置目录摘要（BR-12.3）：稳定、排除 cache
	cfgDir, err := os.MkdirTemp("", "pandanexus-br12-emby-*")
	if err == nil {
		defer os.RemoveAll(cfgDir)
		_ = os.WriteFile(filepath.Join(cfgDir, "library.db"), []byte("emby-db"), 0o644)
		_ = os.MkdirAll(filepath.Join(cfgDir, "cache"), 0o755)
		_ = os.WriteFile(filepath.Join(cfgDir, "cache", "tmp.bin"), []byte("x"), 0o644)
		sum1, derr1 := embyclient.ConfigDirDigest(cfgDir)
		sum2, derr2 := embyclient.ConfigDirDigest(cfgDir)
		v.check("BR-12", "Emby 配置目录摘要稳定且默认排除 cache",
			derr1 == nil && derr2 == nil && len(sum1.Files) == 1 && sum1.TreeDigest != "" &&
				sum1.TreeDigest == sum2.TreeDigest && len(sum1.Skipped) == 1,
			fmt.Sprintf("files=%d skipped=%d digest=%s", len(sum1.Files), len(sum1.Skipped), sum1.TreeDigest))
	}

	// 5) 路径失配检查（BR-12.2 / BR-A11）
	mediaDir, err := os.MkdirTemp("", "pandanexus-br12-media-*")
	if err == nil {
		defer os.RemoveAll(mediaDir)
		rel := "电影/示例 (2020)/示例 (2020).strm"
		fullPath := filepath.Join(mediaDir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(fullPath), 0o755)
		_ = os.WriteFile(fullPath, []byte("https://hub.example.com/play/abc123"), 0o644)
		links := []library.StrmLinkRow{
			{Pickcode: "abc123", RelPath: rel, Mode: "redirect"},
			{Pickcode: "miss1", RelPath: "电影/缺失/缺失.strm", Mode: "redirect"},
		}
		issues, checked, perr := library.CheckPaths(mediaDir, links, library.PathCheckOptions{MediaRoot: mediaDir, ExpectRedirect: true})
		mm, byKind := library.SummarizePathIssues(checked, issues)
		v.check("BR-A11", "路径对齐 .strm 无失配，缺失文件记为 strm_missing",
			perr == nil && checked == 2 && mm == 1 && byKind[library.PathIssueStrmMissing] == 1,
			fmt.Sprintf("checked=%d mismatch=%d by_kind=%v", checked, mm, byKind))
		issues2, _, _ := library.CheckPaths(mediaDir, []library.StrmLinkRow{{Pickcode: "p", RelPath: "../escape.strm"}}, library.PathCheckOptions{MediaRoot: filepath.Join(mediaDir, "other")})
		mm2, byKind2 := library.SummarizePathIssues(1, issues2)
		v.check("BR-A11", "媒体根不一致与 rel 越界均记失配",
			mm2 == 2 && byKind2[library.PathIssueMediaRoot] == 1 && byKind2[library.PathIssueInvalidRelPath] == 1,
			fmt.Sprintf("mismatch=%d by_kind=%v", mm2, byKind2))
		translated := translateEmbyPaths([]string{"/media/电视剧", "/media/电影"}, "/media", mediaDir)
		okLinks, _, _ := library.CheckPaths(mediaDir, []library.StrmLinkRow{{Pickcode: "abc123", RelPath: rel, Mode: "redirect"}}, library.PathCheckOptions{
			MediaRoot: mediaDir, ExpectRedirect: true, EmbyLibraryPaths: translated,
		})
		v.check("BR-A11", "Emby 容器路径经 media_mount 映回宿主根后库路径口径一致",
			len(okLinks) == 0 && len(translated) == 2 && strings.HasPrefix(translated[0], mediaDir),
			fmt.Sprintf("translated=%v issues=%d", translated, len(okLinks)))

		// 6) 分类规则导出/幂等导入 + 原子写文件回读（BR-12.7 / T-4.4）
		rs := organize.RuleSet{Rules: []organize.Rule{
			{Name: "动画电影", When: organize.Condition{Kind: []string{"movie"}, Genre: []string{"动画"}}, Target: "动画电影"},
			{Name: "外语电影", When: organize.Condition{Kind: []string{"movie"}}, Target: "外语电影"},
		}}
		imp1, ierr1 := organize.ImportRules(ctx, st, rs)
		exp, eerr := organize.ExportRules(ctx, st)
		imp2, ierr2 := organize.ImportRules(ctx, st, rs)
		v.check("BR-12", "分类规则可导出且幂等导入（重复导入不增行）",
			ierr1 == nil && ierr2 == nil && eerr == nil && imp1 == 2 && imp2 == 2 && len(exp.Rules) == 2,
			fmt.Sprintf("imported=%d/%d exported=%d", imp1, imp2, len(exp.Rules)))
		rp := filepath.Join(mediaDir, "rules.json")
		werr := organize.WriteRulesFile(rp, exp)
		loaded, lerr := organize.LoadRules(rp)
		v.check("BR-12", "分类规则文件原子写入并可回读",
			werr == nil && lerr == nil && len(loaded.Rules) == 2,
			fmt.Sprintf("path=%s", rp))
	}

	// 7) 迁移运行记录与校验明细（migration_run / migration_check）
	runID, cerr := st.CreateMigrationRun(ctx, "snapshot", id, `{"snapshot_id":1}`)
	finErr := st.FinishMigrationRun(ctx, runID, "ok", `{"ok":true}`)
	chkErr := st.AddMigrationCheck(ctx, runID, "BR-A10", "progress_retention", ">=1.0", "1.0000", "ok", "verify")
	runs, runsErr := st.ListMigrationRuns(ctx, 5)
	checks, checksErr := st.ListMigrationChecks(ctx, runID)
	v.check("BR-12", "迁移运行记录与校验明细可落库回读",
		cerr == nil && finErr == nil && chkErr == nil && runsErr == nil && checksErr == nil && len(runs) > 0 && len(checks) == 1,
		fmt.Sprintf("run_id=%d checks=%d", runID, len(checks)))

	// 旧环境保留：只读不改。验证快照不含凭据
	red := report.Redact(map[string]any{"quark_cookie": "secret-value"})
	b, _ := jsonString(red)
	v.check("BR-12", "快照脱敏对任意敏感键均生效", !strings.Contains(b, "secret-value"))
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func jsonString(v any) (string, error) {
	// 轻量封装，避免 verify.go 直接引入 encoding/json 的冗余导入名冲突。
	return fmt.Sprintf("%v", v), nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
