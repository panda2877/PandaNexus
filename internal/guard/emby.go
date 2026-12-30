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
var inv1LibraryRules = []fieldRule{
	{"EnableRealtimeMonitor", boolOn, "实时监视器：媒体目录文件一变就触发 Emby 自动刮削", false},
	{"SaveLocalMetadata", boolOn, "Emby 把元数据写回媒体目录（会覆盖中枢写的 nfo）", false},
	{"AutomaticRefreshIntervalDays", numPositive, "定期自动刷新元数据", 0},
	{"PlaceholderMetadataRefreshIntervalDays", numPositive, "定期刷新占位符元数据", 0},
	{"EnablePhotos", boolOn, "抓取照片元数据", false},
	{"EnableChapterImageExtraction", boolOn, "抽帧生成章节图（会读取媒体文件）", false},
	{"ExtractChapterImagesDuringLibraryScan", boolOn, "扫描媒体库时抽帧生成章节图", false},
	{"DownloadImagesInAdvance", boolOn, "预下载图片（额外外网请求）", false},
	{"MetadataSavers", listNonEmpty, "启用了元数据保存器", []any{}},
}

// INV-1：服务器级刮削开关。
var inv1ServerRules = []fieldRule{
	{"EnableExternalContentInSuggestions", boolOn, "从外部内容源拉取元数据", false},
	{"EnableSavedMetadataForPeople", boolOn, "保存人物元数据到媒体目录", false},
}

// INV-1：用户策略里的抓取类开关。
var inv1UserRules = []fieldRule{
	{"EnableSubtitleDownloading", boolOn, "Emby 自行下载字幕（外网请求 + 写盘）", false},
}

// INV-2：用户策略里的转码类开关（开启即破坏）。
var inv2UserRules = []fieldRule{
	{"EnableVideoPlaybackTranscoding", boolOn, "允许视频转码（302 直链流与转码流不兼容，且吃满 CPU/带宽）", false},
	{"EnableAudioPlaybackTranscoding", boolOn, "允许音频转码", false},
	{"EnablePlaybackRemuxing", boolOn, "允许转封装", false},
	{"EnableSyncTranscoding", boolOn, "允许同步转码", false},
	{"EnableMediaConversion", boolOn, "允许服务端媒体转换（CPU 消耗）", false},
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
		out = append(out, Signal{
			API:       api,
			FieldPath: prefix + "." + r.Name,
			Value:     formatValue(v),
			Violated:  r.Bad(v),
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

// TranscodeSignals 读取 INV-2 相关字段（用户策略里的转码开关）。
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
