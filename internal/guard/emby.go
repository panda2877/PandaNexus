// emby.go BR-8 不变量的 Emby 侧读取实现（Inspector）。
//
// 字段路径全部来自 2026-12-30 在 xibei16g 的 Emby 4.10.3 上实测回填
// （docs/tech/br-08-invariant-guard.md §1 的「待实测回填」项）：
//
//	INV-1（Emby 侧不得刮削）
//	  GET /Library/VirtualFolders → [].LibraryOptions
//	    EnableRealtimeMonitor / SaveLocalMetadata / AutomaticRefreshIntervalDays
//	    PlaceholderMetadataRefreshIntervalDays / EnablePhotos / EnableChapterImageExtraction
//	    ExtractChapterImagesDuringLibraryScan / DownloadImagesInAdvance / MetadataSavers
//	  GET /System/Configuration
//	    EnableExternalContentInSuggestions / EnableSavedMetadataForPeople
//	  GET /Users → [].Policy
//	    EnableSubtitleDownloading
//	INV-2（禁止资源转码）
//	  GET /Users → [].Policy
//	    EnableVideoPlaybackTranscoding / EnableAudioPlaybackTranscoding
//	    EnablePlaybackRemuxing / EnableSyncTranscoding / EnableMediaConversion
//	  GET /Sessions → [].TranscodingInfo（运行期「已发生转码」证据面）
//	    有 TranscodingInfo ⇒ 正在转码（violated）；空闲会话无该键（ok，Value=none）
//	    Client=PandaNexus 或缺失 UserId 的会话为中枢自身会话，过滤掉
//	    RemoteEndPoint 等 IP 不落库/日志
//	INV-4（入口一致性）
//	  GET {base}/System/Info/Public → Id
package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// EmbyInspector 是基于 Emby REST API 的不变量读取器。
type EmbyInspector struct {
	BaseURL       string       // Emby 原始实例基址，如 http://127.0.0.1:8096
	APIKey        string       // Emby API Key（32 位十六进制）
	Client        *http.Client // 读取用客户端（超时应短，避免拖慢整轮校验）
	ProxyProbeURL string       // INV-3：经代理探测的地址（留空用默认）
	ProxyProbeKey string       // INV-3：探测时带的凭据（TMDB key），可空
	ProxyClient   *http.Client // INV-3：经代理的探测客户端；nil 表示未配置代理
}

// NewEmbyInspector 构造 Inspector；timeout<=0 时用 10s。
func NewEmbyInspector(baseURL, apiKey string, timeout time.Duration) *EmbyInspector {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &EmbyInspector{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		Client:  &http.Client{Timeout: timeout},
	}
}

// fieldRule 是一条字段规则：命中即违反不变量时返回 true。
type fieldRule struct {
	Name   string
	Bad    func(v any) bool
	Why    string // 破坏原因（留证，写进 invariant_check.detail）
	FixVal any    // 违规时应改成的值（一次性初始化写入用）
	// Soft 标记「只记录不判破坏」：该字段与不变量语义不同或影响有限，
	// 读取并留证（页面上能核对），但不计入判定。
	Soft bool
}

// boolOn：布尔开关为 true 即破坏。
func boolOn(v any) bool { b, ok := v.(bool); return ok && b }

// numPositive：数值阈值 > 0 即破坏。
func numPositive(v any) bool {
	switch n := v.(type) {
	case float64:
		return n > 0
	case int:
		return n > 0
	case int64:
		return n > 0
	case json.Number:
		f, err := n.Float64()
		return err == nil && f > 0
	}
	return false
}

// listNonEmpty：列表非空即破坏。
func listNonEmpty(v any) bool {
	switch l := v.(type) {
	case []any:
		return len(l) > 0
	case []string:
		return len(l) > 0
	case map[string]any:
		return len(l) > 0
	}
	return false
}

// INV-1：库选项里的刮削/写入类开关（开启即破坏）。
// INV-1：库选项里的刮削/写入类开关。
// 判据以 docs/tech/br-08-emby-api-probe.md 的只读实测为准：
// 决定性开关是 TypeOptions[].MetadataFetchers / ImageFetchers（见 inv1TypeOptions 单独处理），
// MetadataSavers 非空同样视为「会写回元数据」。
// EnableRealtimeMonitor / EnablePhotos 只记录不判破坏（实测为文件 watcher / 照片库，与元数据刮削不同义）。
var inv1LibraryRules = []fieldRule{
	{"SaveLocalMetadata", boolOn, "Emby 把元数据写回媒体目录（会覆盖中枢写的 nfo）", false, false},
	{"AutomaticRefreshIntervalDays", numPositive, "定期自动刷新元数据", 0, false},
	{"PlaceholderMetadataRefreshIntervalDays", numPositive, "定期刷新占位符元数据", 0, false},
	{"EnableChapterImageExtraction", boolOn, "抽帧生成章节图（会读取媒体文件）", false, false},
	{"ExtractChapterImagesDuringLibraryScan", boolOn, "扫描媒体库时抽帧生成章节图", false, false},
	{"DownloadImagesInAdvance", boolOn, "预下载图片（额外外网请求）", false, false},
	{"MetadataSavers", listNonEmpty, "启用了元数据保存器（等价刮削写入）", []any{}, false},
	{"EnableRealtimeMonitor", boolOn, "实时文件监视器（仅 watcher；真正是否刮削取决于下面的下载器勾选）", false, true},
	{"EnablePhotos", boolOn, "照片库元数据（与影视元数据刮削不同义）", false, true},
	{"DisabledLocalMetadataReaders", listNonEmpty, "禁用了本地 NFO/图片读取（会导致中枢写的 nfo 不被读取）", []any{}, true},
}

// INV-1：服务器级刮削开关。
var inv1ServerRules = []fieldRule{
	{"EnableExternalContentInSuggestions", boolOn, "从外部内容源拉取元数据", false, false},
	{"EnableSavedMetadataForPeople", boolOn, "保存人物元数据到媒体目录", false, false},
}

// INV-1：用户策略里的抓取类开关。
var inv1UserRules = []fieldRule{
	// 实测：Emby 4.10 的 UserPolicy 里**没有**「允许刮削」字段（刮削是管理员级、按库配置），
	// 故用户侧只记录字幕下载开关，不判破坏（避免误判）。
	{"EnableSubtitleDownloading", boolOn, "Emby 自行下载字幕（外网请求 + 写盘；与元数据刮削不同义）", false, true},
}

// INV-2：用户策略里的转码类开关（开启即破坏）。
var inv2UserRules = []fieldRule{
	{"EnableVideoPlaybackTranscoding", boolOn, "允许视频转码（302 直链流与转码流不兼容，且吃满 CPU/带宽）", false, false},
	{"EnableAudioPlaybackTranscoding", boolOn, "允许音频转码", false, false},
	{"EnablePlaybackRemuxing", boolOn, "允许转封装", false, false},
	{"EnableTranscodingQuality", boolOn, "允许客户端选择转码质量（转码链路的入口开关）", false, false},
	{"EnableSyncTranscoding", boolOn, "允许同步转码", false, false},
	{"EnableMediaConversion", boolOn, "允许服务端媒体转换（CPU 消耗）", false, false},
}

type embyVirtualFolder struct {
	Name           string         `json:"Name"`
	CollectionType string         `json:"CollectionType"`
	LibraryOptions map[string]any `json:"LibraryOptions"`
}

type embyUser struct {
	Name   string         `json:"Name"`
	Id     string         `json:"Id"`
	Policy map[string]any `json:"Policy"`
}

type embyPublicInfo struct {
	Id string `json:"Id"`
}

// embySession 是 GET /Sessions 返回的会话（只取判定需要的字段）。
// RemoteEndPoint 等 IP 字段故意不参与任何 Value/Note，避免明文落库或进日志。
type embySession struct {
	Id              string         `json:"Id"`
	UserId          string         `json:"UserId"`
	UserName        string         `json:"UserName"`
	Client          string         `json:"Client"`
	NowPlayingItem  map[string]any `json:"NowPlayingItem"`
	TranscodingInfo map[string]any `json:"TranscodingInfo"`
}

// isSelfSession 判断是否为中枢自己接入 Emby 的会话（需过滤，不计入运行期转码）。
func (s embySession) isSelfSession() bool {
	return strings.EqualFold(strings.TrimSpace(s.Client), "PandaNexus") ||
		strings.TrimSpace(s.UserId) == ""
}

// sessionTranscodeSignal 把 /Sessions 读数汇总成一条可观测的 INV-2 信号：
//   - 任一外部会话带 TranscodingInfo ⇒ violated（Note 列字段与取值）
//   - 只有空闲/直连会话 ⇒ ok，Value=none
func sessionTranscodeSignal(api string, sessions []embySession) Signal {
	sg := Signal{API: api, FieldPath: "Sessions", Value: "none"}
	var transcoding []string
	for _, s := range sessions {
		if s.isSelfSession() {
			continue
		}
		if len(s.TranscodingInfo) == 0 {
			continue
		}
		ti := s.TranscodingInfo
		parts := []string{
			"Client=" + formatValue(s.Client),
			"VideoCodec=" + formatValue(ti["VideoCodec"]),
			"AudioCodec=" + formatValue(ti["AudioCodec"]),
			"TranscodeReasons=" + formatValue(ti["TranscodeReasons"]),
		}
		transcoding = append(transcoding, strings.Join(parts, " "))
	}
	if len(transcoding) == 0 {
		sg.Note = "运行期无转码会话（空闲或直连播放）"
		return sg
	}
	sg.Value = "transcoding"
	sg.Violated = true
	sg.Note = "运行期会话存在 TranscodingInfo，正在转码：" + strings.Join(transcoding, "；")
	return sg
}

// getJSON 读一个 Emby JSON 接口；非 200 返回错误（调用方据此记「无信号源」）。
func (i *EmbyInspector) getJSON(ctx context.Context, path string, out any) error {
	if i.BaseURL == "" {
		return fmt.Errorf("guard: Emby 基址未配置")
	}
	u := i.BaseURL + path
	if i.APIKey != "" {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "api_key=" + i.APIKey
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("guard: 构造请求 %s 失败: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	client := i.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("guard: 请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("guard: 读取 %s 失败: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("guard: %s 返回 HTTP %d", path, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("guard: 解析 %s 失败: %w", path, err)
	}
	return nil
}

// applyRules 按规则表逐字段判定，产出留证信号（BR-8.5：接口 + 字段 + 取值 + 时间）。
func applyRules(api, prefix string, src map[string]any, rules []fieldRule) []Signal {
	var out []Signal
	for _, r := range rules {
		v, ok := src[r.Name]
		if !ok {
			continue // 字段不存在（版本差异）→ 不产生信号，也不算破坏
		}
		violated := r.Bad(v)
		if r.Soft {
			violated = false // 只记录不判破坏
		}
		out = append(out, Signal{
			API:       api,
			FieldPath: prefix + "." + r.Name,
			Value:     formatValue(v),
			Violated:  violated,
			Note:      r.Why,
		})
	}
	return out
}

func formatValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", t), "0"), ".")
	case nil:
		return ""
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

// typeOptionSignals 按「库 × 类型」给出下载器勾选信号（BR-8.5：每库每类型各留一条证）。
func typeOptionSignals(api string, f embyVirtualFolder) []Signal {
	raw, ok := f.LibraryOptions["TypeOptions"]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []Signal
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typeName := fmt.Sprintf("%v", m["Type"])
		for _, key := range []string{"MetadataFetchers", "ImageFetchers"} {
			v, has := m[key]
			if !has {
				continue
			}
			out = append(out, Signal{
				API:       api,
				FieldPath: fmt.Sprintf("LibraryOptions[%s].TypeOptions[%d:%s].%s", f.Name, i, typeName, key),
				Value:     formatValue(v),
				Violated:  listNonEmpty(v),
				Note:      "按类型勾选了下载器：Emby 会去外网抓取元数据/图片（INV-1 的决定性开关）",
			})
		}
	}
	return out
}

// ScrapeSignals 读取 INV-1 相关字段：库选项 + 服务器配置 + 用户策略。
func (i *EmbyInspector) ScrapeSignals(ctx context.Context) ([]Signal, error) {
	var out []Signal
	apiVF := i.BaseURL + "/Library/VirtualFolders"
	var folders []embyVirtualFolder
	if err := i.getJSON(ctx, "/Library/VirtualFolders", &folders); err != nil {
		out = append(out, Signal{API: apiVF, FieldPath: "LibraryOptions", Err: err})
	} else {
		for _, f := range folders {
			for _, sg := range applyRules(apiVF, "LibraryOptions["+f.Name+"]", f.LibraryOptions, inv1LibraryRules) {
				out = append(out, sg)
			}
			// TypeOptions：按类型勾选的元数据/图片下载器 —— 真正决定「Emby 会不会去外网刮」的开关。
			for _, sg := range typeOptionSignals(apiVF, f) {
				out = append(out, sg)
			}
		}
	}

	apiCfg := i.BaseURL + "/System/Configuration"
	var cfg map[string]any
	if err := i.getJSON(ctx, "/System/Configuration", &cfg); err != nil {
		out = append(out, Signal{API: apiCfg, FieldPath: "SystemConfiguration", Err: err})
	} else {
		out = append(out, applyRules(apiCfg, "SystemConfiguration", cfg, inv1ServerRules)...)
	}

	apiUsers := i.BaseURL + "/Users"
	var users []embyUser
	if err := i.getJSON(ctx, "/Users", &users); err != nil {
		out = append(out, Signal{API: apiUsers, FieldPath: "Policy", Err: err})
	} else {
		for _, u := range users {
			out = append(out, applyRules(apiUsers, "Policy["+u.Name+"]", u.Policy, inv1UserRules)...)
		}
	}
	return out, nil
}

// TranscodeSignals 读取 INV-2 相关字段：用户策略里的静态转码开关 +
// GET /Sessions 的运行期转码证据面（TranscodingInfo）。
// 每轮都会留一条 Sessions 读数信号：无转码 → ok（Value=none）；
// 有会话正在转码 → violated；/Sessions 读取失败 → Err（无信号源，不得当 ok）。
func (i *EmbyInspector) TranscodeSignals(ctx context.Context) ([]Signal, error) {
	apiUsers := i.BaseURL + "/Users"
	var users []embyUser
	if err := i.getJSON(ctx, "/Users", &users); err != nil {
		return []Signal{{API: apiUsers, FieldPath: "Policy", Err: err}}, err
	}
	var out []Signal
	for _, u := range users {
		out = append(out, applyRules(apiUsers, "Policy["+u.Name+"]", u.Policy, inv2UserRules)...)
	}

	apiSessions := i.BaseURL + "/Sessions"
	var sessions []embySession
	if err := i.getJSON(ctx, "/Sessions", &sessions); err != nil {
		out = append(out, Signal{API: apiSessions, FieldPath: "Sessions", Err: err})
	} else {
		out = append(out, sessionTranscodeSignal(apiSessions, sessions))
	}
	return out, nil
}

// ServerID 读取某入口的 ServerId（INV-4）。base 可以是 Emby 原始实例，
// 也可以是入口层的 /emby 路径前缀。
func (i *EmbyInspector) ServerID(ctx context.Context, base string) (Signal, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	api := base + "/System/Info/Public"
	var info embyPublicInfo
	client := i.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return Signal{API: api, FieldPath: "Id", Err: err}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Signal{API: api, FieldPath: "Id", Err: err}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return Signal{API: api, FieldPath: "Id", Err: fmt.Errorf("guard: %s 返回 HTTP %d", api, resp.StatusCode)}, fmt.Errorf("guard: %s 返回 HTTP %d", api, resp.StatusCode)
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return Signal{API: api, FieldPath: "Id", Err: err}, err
	}
	return Signal{API: api, FieldPath: "Id", Value: info.Id}, nil
}

// ProxyReachable 探测「经代理出网能否访问 TMDB」（INV-3）。
// 拿到任何 HTTP 响应即视为可达（401 说明网络通、只是凭据问题）；传输错误才算不可达。
func (i *EmbyInspector) ProxyReachable(ctx context.Context) (Signal, error) {
	sg := Signal{API: "proxy", FieldPath: "tmdb_reachable"}
	if i.ProxyClient == nil {
		sg.Value = "未配置代理"
		sg.Violated = true
		sg.Note = "未配置 proxy.url，刮削无法经代理出网（BR-4.3）"
		return sg, nil
	}
	target := strings.TrimSpace(i.ProxyProbeURL)
	if target == "" {
		target = "https://api.themoviedb.org/3/configuration"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		sg.Err = err
		return sg, err
	}
	if i.ProxyProbeKey != "" {
		if strings.HasPrefix(i.ProxyProbeKey, "eyJ") {
			// v4 Read Token：走 Authorization 头（api_key 参数只认 v3 密钥）
			req.Header.Set("Authorization", "Bearer "+i.ProxyProbeKey)
		} else {
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			req.URL.RawQuery += sep + "api_key=" + i.ProxyProbeKey
		}
	}
	resp, err := i.ProxyClient.Do(req)
	if err != nil {
		sg.Value = "unreachable: " + err.Error()
		sg.Violated = true
		sg.Note = "经代理访问 TMDB 不可达（刮削链路静默停摆风险）"
		return sg, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	sg.Value = "reachable (HTTP " + fmt.Sprintf("%d", resp.StatusCode) + ")"
	sg.Note = "经代理访问 TMDB 可达"
	return sg, nil
}
