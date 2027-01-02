// Package config 加载中枢的静态配置（config.yaml）。
// 密钥类字段（Cookie / API Key / 代理地址）不得进日志，读取时用 Redacted 输出。
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是中枢的静态配置（architecture.md §5 存储分层「配置」一行）。
type Config struct {
	Server   Server   `yaml:"server" json:"server"`
	Data     Data     `yaml:"data" json:"data"`
	Media    Media    `yaml:"media" json:"media"`
	Proxy    Proxy    `yaml:"proxy" json:"proxy"`
	Emby     Emby     `yaml:"emby" json:"emby"`
	TMDB     TMDB     `yaml:"tmdb" json:"tmdb"`
	Netdisk  Netdisk  `yaml:"netdisk" json:"netdisk"`
	Playback Playback `yaml:"playback" json:"playback"`
	Gateway  Gateway  `yaml:"gateway" json:"gateway"`
	Organize Organize `yaml:"organize" json:"organize"`
	Patrol   Patrol   `yaml:"patrol" json:"patrol"`
	Transfer Transfer `yaml:"transfer" json:"transfer"`
	Search   Search   `yaml:"search" json:"search"`
	Upstream Upstream `yaml:"upstream" json:"upstream"`
	Metadata Metadata `yaml:"metadata" json:"metadata"`
	Library  Library  `yaml:"library" json:"library"`
	Guard    Guard    `yaml:"guard" json:"guard"`
	Notifier Notifier `yaml:"notifier" json:"notifier"`
	Health   Health   `yaml:"health" json:"health"`
	Capacity Capacity `yaml:"capacity" json:"capacity"`
	Report   Report   `yaml:"report" json:"report"`
	Exposure Exposure `yaml:"exposure" json:"exposure"`
}

// Report 是 BR-11 报告留存与上限配置（默认值见 Default）。
// 语义与 search.history_days / health.record_retention_days 同口径：
// 天数 <= 0 表示该层不做按时间清理；max_total_bytes <= 0 表示不做总量上限。
// 清理由 serve 启动时与每日定时触发（EnforceRetention），同时落 retention_policy。
type Report struct {
	RawRetentionDays     int   `yaml:"raw_retention_days" json:"raw_retention_days"`         // raw 原始层保留天数，默认 7；<= 0 表示不清理
	SummaryRetentionDays int   `yaml:"summary_retention_days" json:"summary_retention_days"` // derived 摘要层保留天数，默认 90；<= 0 表示不清理
	MaxTotalBytes        int64 `yaml:"max_total_bytes" json:"max_total_bytes"`               // 报告目录总量上限（字节），默认 209715200（200MB）；<= 0 表示不限
}

// BR-11 报告留存缺省值（raw 7 天 / 摘要 90 天 / 总量 200MB）。
const (
	DefaultReportRawRetentionDays     = 7
	DefaultReportSummaryRetentionDays = 90
	DefaultReportMaxTotalBytes        = 200 << 20 // 209715200
)

// RetentionDurations 把 report: 配置段换算成 report.Service 的入参语义：
// 天数 > 0 → 对应时长；<= 0 → -1（通知 report 包「该项不清理」）；
// max_total_bytes > 0 → 字节上限；<= 0 → -1（不限总量）。
// report.Config 的 0 表示「用默认值」，所以这里必须把「显式关闭」映射成负值。
func (r Report) RetentionDurations() (raw, summary time.Duration, maxBytes int64) {
	raw, summary, maxBytes = -1, -1, -1
	if r.RawRetentionDays > 0 {
		raw = time.Duration(r.RawRetentionDays) * 24 * time.Hour
	}
	if r.SummaryRetentionDays > 0 {
		summary = time.Duration(r.SummaryRetentionDays) * 24 * time.Hour
	}
	if r.MaxTotalBytes > 0 {
		maxBytes = r.MaxTotalBytes
	}
	return raw, summary, maxBytes
}

// Health 是 BR-7 周期巡检与深探测阈值配置（默认值见 Default）。
type Health struct {
	Enabled               bool    `yaml:"enabled" json:"enabled"`                                 // 是否启用周期巡检（默认 true）
	AliveIntervalSec      int     `yaml:"alive_interval_sec" json:"alive_interval_sec"`           // 存活探测周期（秒），默认 60
	FunctionIntervalSec   int     `yaml:"function_interval_sec" json:"function_interval_sec"`     // 功能可用探测周期（秒），默认 300
	DeepIntervalSec       int     `yaml:"deep_interval_sec" json:"deep_interval_sec"`             // 深探测周期（秒），默认 600
	BackoffBaseSec        int     `yaml:"backoff_base_sec" json:"backoff_base_sec"`               // 失败指数退避起始（秒），默认 30
	BackoffMaxSec         int     `yaml:"backoff_max_sec" json:"backoff_max_sec"`                 // 失败指数退避封顶（秒），默认 600
	ProbeTimeoutSec       int     `yaml:"probe_timeout_sec" json:"probe_timeout_sec"`             // 单次探测超时（秒），默认 8
	FailAlertThreshold    int     `yaml:"fail_alert_threshold" json:"fail_alert_threshold"`       // 连续失败达 N 次才 Raise 告警（1=首次失败即告），默认 2
	RecordRetentionDays   int     `yaml:"record_retention_days" json:"record_retention_days"`     // probe_record 保留天数，默认 30；<= 0 表示不清理
	InvalidRatioThreshold float64 `yaml:"invalid_ratio_threshold" json:"invalid_ratio_threshold"` // 直链失效比例告警阈值，默认 0.01
	FailedTaskThreshold   int     `yaml:"failed_task_threshold" json:"failed_task_threshold"`     // 失败转存任务数告警阈值，默认 5
	OrganizeStuckMinutes  int     `yaml:"organize_stuck_minutes" json:"organize_stuck_minutes"`   // 待整理滞留时长阈值（分钟），默认 60
}

// Exposure 是 BR-10.5 暴露面清单的部署相关覆盖项（默认值见 Default）。
// SSH 默认按 BR-10.6 口径记为 0.0.0.0:22 且不公网可见；公网服务器阶段如 SSH 经端口映射对外可达，
// 用 SSHAddr / SSHPublic 显式声明实际对外地址与可见性，避免清单与实测不一致。
type Exposure struct {
	SSHAddr   string `yaml:"ssh_addr" json:"ssh_addr"`     // SSH 暴露地址（host:port，如 103.39.66.167:48871）；空 => 0.0.0.0:22
	SSHPublic bool   `yaml:"ssh_public" json:"ssh_public"` // SSH 是否公网可见；默认 false（BR-10.6）
}

// Capacity 是 BR-9 容量与配额采集配置（默认值见 Default）。
// interval / quota_ttl 用 Go duration 写法（如 10m、30m），yaml.v3 直接按 time.ParseDuration 解析。
type Capacity struct {
	Enabled             bool          `yaml:"enabled" json:"enabled"`                             // 是否启用周期容量采集（默认 true）
	Interval            time.Duration `yaml:"interval" json:"interval"`                           // 采集周期，默认 10m（刷新配额/宿主盘/索引）
	QuotaTTL            time.Duration `yaml:"quota_ttl" json:"quota_ttl"`                         // 配额缓存周期，默认 30m（BR-R1：窗口内不重复调网盘，失败也计窗口）
	DiskWarnPercent     float64       `yaml:"disk_warn_percent" json:"disk_warn_percent"`         // 宿主盘/配额 warning 阈值（%），默认 80
	DiskCriticalPercent float64       `yaml:"disk_critical_percent" json:"disk_critical_percent"` // 宿主盘/配额 critical 阈值（%），默认 90
	// QuotaProbe 按供应商控制是否真正向网盘发起配额查询（默认全 false）。
	// 风控优先（BR-R1）：配额端点与字段由推断得出、需 M-11 真机核对；
	// false 时不发任何网盘请求、对应目标一律记 no_signal（BR-7.12）。
	// YAML 写法：`quota_probe: {p115: false, quark: true}`；也接受单布尔 `quota_probe: true|false`
	// （同开/同关两家，兼容旧写法）。
	QuotaProbe QuotaProbe `yaml:"quota_probe" json:"quota_probe"`
}

// QuotaProbe 是 BR-9 按供应商的配额探测开关。
type QuotaProbe struct {
	P115  bool `yaml:"p115" json:"p115"`   // 115 配额探测（默认 false：端点与字段待 M-11 真机实测）
	Quark bool `yaml:"quark" json:"quark"` // 夸克配额探测（默认 false；真机实测 Quark /member 字段已命中，可单独开）
}

// UnmarshalYAML 同时接受映射写法（p115 / quark）与旧的单布尔写法（true/false 同开同关）。
func (q *QuotaProbe) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var b bool
		if err := node.Decode(&b); err != nil {
			return err
		}
		q.P115, q.Quark = b, b
		return nil
	}
	type raw QuotaProbe
	var r raw
	if err := node.Decode(&r); err != nil {
		return err
	}
	*q = QuotaProbe(r)
	return nil
}

// DefaultCapacityInterval / DefaultCapacityQuotaTTL 是 BR-9 采集与配额缓存的缺省周期。
const (
	DefaultCapacityInterval = 10 * time.Minute
	DefaultCapacityQuotaTTL = 30 * time.Minute
)

// Notifier 是外部通知通道配置（BR-7 §1）。
type Notifier struct {
	AstrBot AstrBot `yaml:"astrbot" json:"astrbot"`
}

// AstrBot 是走 AstrBot Open API 的通知通道（4.30 起提供 POST /api/im/message，
// 消息直接投递到平台会话，不经过 LLM）。鉴权用带 scope=im 的 Open API Key。
// APIKey 留空时中枢从凭据库读（credential 表，AES-GCM 加密）。
type AstrBot struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	BaseURL    string `yaml:"base_url" json:"base_url"`
	APIKey     string `yaml:"api_key" json:"api_key"`
	UMO        string `yaml:"umo" json:"umo"`
	TimeoutSec int    `yaml:"timeout_sec" json:"timeout_sec"`
}

// Search 是 BR-1 资源发现的来源清单配置（可插拔，支持多源）。
type Search struct {
	Sources         []SearchSource `yaml:"sources" json:"sources"`
	TimeoutSec      int            `yaml:"timeout_sec" json:"timeout_sec"`             // 单源检索超时（秒），默认 20（AniBT/dyyjv 实测可达 17s+）
	AnimeTimeoutSec int            `yaml:"anime_timeout_sec" json:"anime_timeout_sec"` // 纯动漫源独立检索超时（秒），默认 6，避免拖慢整页；不超过 timeout_sec
	// 来源后台定时探活与自动停用/恢复（serve 常驻，独立于搜盘请求）。
	SourceProbeIntervalSec  int    `yaml:"source_probe_interval_sec" json:"source_probe_interval_sec"`   // 启用中来源后台巡检周期（秒），默认 1800；0 关闭自动巡检
	SourceReviveIntervalSec int    `yaml:"source_revive_interval_sec" json:"source_revive_interval_sec"` // 已自动停用来源的复活探测间隔（秒），默认 7200
	AutoDisableAfterHours   int    `yaml:"auto_disable_after_hours" json:"auto_disable_after_hours"`     // 持续失效达到该小时数自动停用，默认 24
	AutoDisableFailCount    int    `yaml:"auto_disable_fail_count" json:"auto_disable_fail_count"`       // 或连续失败达到该次数自动停用，默认 20
	SourceProbeKeyword      string `yaml:"source_probe_keyword" json:"source_probe_keyword"`             // 后台探活使用的轻量探测词，默认 "1080p"
	// HistoryDays 是检索历史保留天数（BR-1 §7.3）：默认 90；显式配 0 或负数表示不清理。
	// 语义依赖 Load 先取 Default() 再 Unmarshal：未配置时保持 90，显式 0/负数不被 ApplyDefaults 覆写。
	HistoryDays int `yaml:"history_days" json:"history_days"`
}

// SearchSource 是单个检索来源的配置项（BR-1.2 来源定义）。
type SearchSource struct {
	Name     string            `yaml:"name" json:"name"`         // 来源名（展示用，唯一）
	Kind     string            `yaml:"kind" json:"kind"`         // 适配器类型：unknown kind 忽略；内置 dmhy|mikan|acgrip|nyaa|anibt|animegarden|panhub|melost|quark4k|dyyjv|pansearch|ouge|wanou|rss|tg-channel|site
	URL      string            `yaml:"url" json:"url"`           // 主地址 / RSS 地址
	Enabled  bool              `yaml:"enabled" json:"enabled"`   // 是否启用（停用仍保留在清单中）
	Tags     string            `yaml:"tags" json:"tags"`         // 标签（逗号分隔，可用于推导支持渠道）
	Priority int               `yaml:"priority" json:"priority"` // 优先级（仅用于分组展示顺序）
	Options  map[string]string `yaml:"options" json:"options"`   // 适配器私有选项
}

// DefaultSearchSources 返回首发来源清单（2026-12-28 按「公开源清单 + 本机直连实测」筛选，M-1 PanSou 基线已取消）。
// 实测启用的公开源：mikanime.tv、animegarden（api.animes.garden）、anibt（/rss/magnets.xml，响应慢）、
// melost（panhub 插件）、quark4k、dyyjv（panhub 插件，站点慢）、ouge / wanou（panhub 插件，同一上游 woog.nxog.eu.org）。
// dmhy/acgrip/nyaa 直连超时；2026-12-30 xibei16g mihomo 出口加 DOMAIN 规则后经代理实测可达（dmhy RSS 2.7MB / acgrip 27KB / nyaa 200），改为默认启用。
// pansearch：mihomo 出口下 TLS 握手被对端拒（decode error 562），保留默认停用。
// tg-channel（2026-12-29/30 实测）：t.me/s/<频道> 经代理 302→频道主页，预览页无 tgme_widget_message 内容；
// 默认停用，待自建 RSSHub 或其他抓取通道后再启用。
func DefaultSearchSources() []SearchSource {
	return []SearchSource{
		{Name: "mikan", Kind: "mikan", URL: "https://mikanime.tv/RSS/Search", Enabled: true, Priority: 50, Tags: "anime,bt,torrent"},
		{Name: "animegarden", Kind: "animegarden", URL: "https://api.animes.garden/resources", Enabled: true, Priority: 45, Tags: "anime,bt,magnet,torrent", Options: map[string]string{"page_size": "20"}},
		{Name: "dmhy", Kind: "dmhy", URL: "https://share.dmhy.org/topics/rss/rss.xml", Enabled: true, Priority: 50, Tags: "anime,bt,magnet,torrent"},
		{Name: "acgrip", Kind: "acgrip", URL: "https://acg.rip/.xml", Enabled: true, Priority: 40, Tags: "anime,bt,magnet,torrent"},
		{Name: "nyaa", Kind: "nyaa", URL: "https://nyaa.si/?page=rss", Enabled: true, Priority: 40, Tags: "anime,bt,magnet,torrent"},
		{Name: "anibt", Kind: "anibt", URL: "https://anibt.net/rss/magnets.xml", Enabled: true, Priority: 30, Tags: "anime,bt,magnet,torrent"},
		{Name: "melost", Kind: "panhub", URL: "https://www.melost.cn", Enabled: true, Priority: 35, Tags: "pan,115,quark,baidu,other", Options: map[string]string{"site": "melost", "pages": "1"}},
		{Name: "quark4k", Kind: "quark4k", URL: "https://quark4k.com", Enabled: true, Priority: 35, Tags: "pan,115,quark,baidu,other"},
		{Name: "dyyjv", Kind: "panhub", URL: "https://dyyjv.com", Enabled: true, Priority: 30, Tags: "pan,115,quark,baidu,other", Options: map[string]string{"site": "dyyjv", "max_details": "2"}},
		{Name: "pansearch", Kind: "panhub", URL: "https://www.pansearch.me", Enabled: false, Priority: 30, Tags: "pan,115,quark,baidu,other", Options: map[string]string{"site": "pansearch", "pages": "1"}},
		{Name: "ouge", Kind: "panhub", URL: "https://woog.nxog.eu.org", Enabled: true, Priority: 30, Tags: "pan,115,quark,baidu,other", Options: map[string]string{"site": "ouge"}},
		{Name: "wanou", Kind: "panhub", URL: "https://woog.nxog.eu.org", Enabled: true, Priority: 25, Tags: "pan,115,quark,baidu,other", Options: map[string]string{"site": "wanou"}},
		// tg-channel：预览抓取通道需频道本身开放 t.me/s 网页预览。2026-12-30 实测：
		// 开放预览且回盘链接多：QuarkShare（夥克，t.me/s/QuarkShare）、yunpanxunlei（迅雷云盘为主，属「其他网盘→仅展示」）；
		// quanku123 / Aliyundrive_Share 等大量频道未开放预览（跳落地页），保留为停用示例。
		{Name: "tg-quarkshare", Kind: "tg-channel", URL: "https://t.me/s/QuarkShare", Enabled: true, Priority: 25, Tags: "pan,quark"},
		{Name: "tg-yunpanxunlei", Kind: "tg-channel", URL: "https://t.me/s/yunpanxunlei", Enabled: true, Priority: 20, Tags: "pan,other,xunlei"},
		// 以下频道未开放 t.me/s 网页预览（抓取会明确报错），保留停用示例。
		{Name: "tg-quanku123", Kind: "tg-channel", URL: "https://t.me/s/quanku123", Enabled: false, Priority: 25, Tags: "pan,115,quark,uc,baidu"},
		{Name: "tg-aliyundrive", Kind: "tg-channel", URL: "https://t.me/s/Aliyundrive_Share", Enabled: false, Priority: 25, Tags: "pan,aliyun,115,quark"},
	}
}

// Upstream 是 BR-1 §8「上游来源变更提示」的低频订阅配置。
// 只拉取上游仓库 commit atom 源、幂等落 upstream_notice，不自动改代码。
type Upstream struct {
	Enabled       bool           `yaml:"enabled" json:"enabled"`               // 是否启用定时同步，默认 true
	IntervalHours int            `yaml:"interval_hours" json:"interval_hours"` // 同步间隔（小时），默认 24
	Feeds         []UpstreamFeed `yaml:"feeds" json:"feeds"`                   // 订阅源（GitHub 仓库 commit atom 源）
}

// UpstreamFeed 是单个上游订阅源：repo 为仓库标识（owner/repo），url 为 commit atom 地址。
type UpstreamFeed struct {
	Repo string `yaml:"repo" json:"repo"` // 仓库标识（owner/repo），用于落库与展示
	URL  string `yaml:"url" json:"url"`   // commit atom 源地址；留空按 GitHub 默认分支 commits.atom 派生
}

// DefaultUpstreamFeeds 返回文档（docs/tech/br-01-resource-discovery.md §8）已列明的订阅目标：
// PanHub 插件目录（wu529778790/panhub.shenzjd.com）与 Prowlarr/Indexers 定义仓库。
// 不在文档中的仓库不预置；需要增删订阅源改 config.yaml 的 upstream.feeds。
func DefaultUpstreamFeeds() []UpstreamFeed {
	return []UpstreamFeed{
		{Repo: "wu529778790/panhub.shenzjd.com", URL: "https://github.com/wu529778790/panhub.shenzjd.com/commits.atom"},
		{Repo: "Prowlarr/Indexers", URL: "https://github.com/Prowlarr/Indexers/commits.atom"},
	}
}

// Gateway 是入口层常驻播放网关（BR-R4 降级路径，独立于中枢的进程）。
type Gateway struct {
	Addr string `yaml:"addr" json:"addr"` // 网关监听地址（对外），如 0.0.0.0:8080
	Hub  string `yaml:"hub" json:"hub"`   // 中枢内部地址，如 http://127.0.0.1:8081
}

type Server struct {
	Addr       string `yaml:"addr" json:"addr"`                 // 监听地址，如 127.0.0.1:8080
	BaseURL    string `yaml:"base_url" json:"base_url"`         // 对外基地址（公网/内网），可空
	LanBaseURL string `yaml:"lan_base_url" json:"lan_base_url"` // 局域网接入基地址（BR-6，供客户端接入页展示）；留空回退 base_url
	WanBaseURL string `yaml:"wan_base_url" json:"wan_base_url"` // 家外/公网接入基地址（BR-6，供客户端接入页展示）；留空回退 base_url
}

// EntryBaseURL 返回中枢入口基地址：base_url，空则回退 http://+addr（去尾斜杠）。
func (s Server) EntryBaseURL() string {
	entry := strings.TrimRight(s.BaseURL, "/")
	if entry == "" {
		entry = "http://" + s.Addr
	}
	return entry
}

// LanBase 返回局域网接入基地址：lan_base_url，空则回退入口地址。
func (s Server) LanBase() string {
	if v := strings.TrimRight(s.LanBaseURL, "/"); v != "" {
		return v
	}
	return s.EntryBaseURL()
}

// WanBase 返回家外接入基地址：wan_base_url，空则回退入口地址。
func (s Server) WanBase() string {
	if v := strings.TrimRight(s.WanBaseURL, "/"); v != "" {
		return v
	}
	return s.EntryBaseURL()
}

type Data struct {
	Dir string `yaml:"dir" json:"dir"` // 数据根：SQLite + raw + reports
}

type Media struct {
	Root string `yaml:"root" json:"root"` // 媒体库根（.strm + nfo + 图片）
}

type Proxy struct {
	URL string `yaml:"url" json:"url"` // 中枢出网代理（HTTP/SOCKS），如 http://127.0.0.1:7890
	// Routes 是「走代理的域名后缀」清单（子域也算命中）。命中走 proxy.url，其余直连——
	// 墙内源（115 / 夸克 / Emby / 播放）永远直连。显式写空数组可关闭分流。
	Routes []string `yaml:"routes" json:"routes"`
	// Controller 是 mihomo external-controller 地址（节点管理 + 出网自愈）。留空则不做节点管理。
	Controller string `yaml:"controller" json:"controller"`
	// ControllerSecret 是 mihomo 控制口的 secret；留空则从凭据库读（credential 名 mihomo_secret）。
	ControllerSecret string `yaml:"controller_secret" json:"controller_secret"`
	// Group 是可手动切换节点的组名（默认「自动选择」；mihomo 的 URLTest/Fallback 组也能切）。
	Group string `yaml:"group" json:"group"`
	// ProbeURL 是出网可达性探活的目标地址（默认 TMDB /configuration）。
	ProbeURL string `yaml:"probe_url" json:"probe_url"`
	// ProbeTimeoutSec 是探活超时（秒）。
	ProbeTimeoutSec int `yaml:"probe_timeout_sec" json:"probe_timeout_sec"`
	// RecoverAttempts 是出网自愈最多换几个节点。
	RecoverAttempts int `yaml:"recover_attempts" json:"recover_attempts"`
}

// DefaultProxyRoutes 返回默认走代理的域名后缀：境外搜盘源 + 境外 feed。
// 不含墙内源，也不含 mikan（实测直连可用、走代理反而失败）。
func DefaultProxyRoutes() []string {
	return []string{
		"dmhy.org", "acg.rip", "nyaa.si", "pansearch.me", "t.me",
		"github.com", "githubusercontent.com", "objects.githubusercontent.com",
		"themoviedb.org", "tmdb.org",
	}
}

type Emby struct {
	BaseURL        string `yaml:"base_url" json:"base_url"`
	APIKey         string `yaml:"api_key" json:"api_key"`
	LibraryRefresh bool   `yaml:"library_refresh" json:"library_refresh"`
	// Prewarm 是 BR-5.8 方案 A「入库后起播探测预热」开关：入库/扫库后由中枢主动调一次
	// Emby PlaybackInfo，让 Emby 提前完成对该 .strm 的媒体探测并缓存（首次探测 ~3.4s 实测，
	// 之后 15ms）。默认 true（Emby 4.10 不读 nfo 里的 streamdetails，只能在扫库后预热）。
	// 实际生效还要求 library_refresh=true 且配了 base_url；显式写 false 可关闭。
	Prewarm bool `yaml:"prewarm" json:"prewarm"`
	// MediaMount 是 Emby 容器内挂载 media.root 的前缀（Emby 返回的 item Path 以它开头）。
	// 默认 "/media"；用于把 Emby 的 item.Path 映射回中枢的 strm_rel_path。
	MediaMount string `yaml:"media_mount" json:"media_mount"`
}

type TMDB struct {
	APIKey       string `yaml:"api_key" json:"api_key"`
	Lang         string `yaml:"lang" json:"lang"`
	FallbackLang string `yaml:"fallback_lang" json:"fallback_lang"`
	// BaseURL / ImageBaseURL 可覆盖 TMDB 端点（默认官方地址；本地假服务与镜像站用）。
	BaseURL      string `yaml:"base_url" json:"base_url"`
	ImageBaseURL string `yaml:"image_base_url" json:"image_base_url"`
}

// Guard 是 BR-8 不变量守护的周期配置（需求验收：破坏后 1 分钟内告警，比 BR-A8 的 ≤5 分钟更严）。
type Guard struct {
	Enabled     bool `yaml:"enabled" json:"enabled"`           // 是否启用周期校验（默认 true）
	IntervalSec int  `yaml:"interval_sec" json:"interval_sec"` // 校验间隔（秒），默认 60（需求 1 分钟内告警）
}

// Metadata 是 BR-4 元数据刮削的调度与节流配置。
// 出网走 proxy.url（BR-4.3），刮削请求必须经代理；未配置代理时直连（仅本地开发可用）。
type Metadata struct {
	Enabled           bool    `yaml:"enabled" json:"enabled"`                         // 是否启用刮削服务（默认 true）
	ScrapeOnOrganize  bool    `yaml:"scrape_on_organize" json:"scrape_on_organize"`   // 整理完成后自动刮削（BR-4 §4 触发）
	MinGapMS          int     `yaml:"min_gap_ms" json:"min_gap_ms"`                   // 两次 TMDB 请求最小间隔（毫秒），默认 800
	Jitter            float64 `yaml:"jitter" json:"jitter"`                           // 间隔抖动比例 0..1，默认 0.5
	BackoffBaseMS     int     `yaml:"backoff_base_ms" json:"backoff_base_ms"`         // 失败退避基数（毫秒），默认 20000
	BackoffMaxMS      int     `yaml:"backoff_max_ms" json:"backoff_max_ms"`           // 失败退避上限（毫秒），默认 600000
	FailThreshold     int     `yaml:"fail_threshold" json:"fail_threshold"`           // TMDB 连续失败多少次判定出网不可达，默认 3
	MaxImageMB        int     `yaml:"max_image_mb" json:"max_image_mb"`               // 单张图片下载上限（MB），默认 10
	ResumeIntervalSec int     `yaml:"resume_interval_sec" json:"resume_interval_sec"` // 挂起后的恢复探测间隔（秒），默认 300
	BatchLimit        int     `yaml:"batch_limit" json:"batch_limit"`                 // 「全部重刮」单批条目上限，默认 200
	// EmbyRefreshMinGapSec 是刮削落盘后触发 Emby 库刷新的最小间隔（秒），默认 300。
	// INV-1 已关闭 Emby 实时监视器，新写的 nfo/图片需显式刷新才被 Emby 读到（BR-4.2）。
	EmbyRefreshMinGapSec int `yaml:"emby_refresh_min_gap_sec" json:"emby_refresh_min_gap_sec"`
	// Assets 是「可选落地项」开关（BR-4 §3 落地清单里「可选（默认关）」那一行）。
	Assets MetadataAssets `yaml:"assets" json:"assets"`
}

// MetadataAssets 控制附加图片（logo / 剧照 / 演员头像）是否落地。
// 默认全部关闭——既有部署行为不变；开启后按 Emby 本地图片命名约定落地：
//
//	logo     → clearlogo.png（Emby 识别 clearlogo.*）
//	剧照     → fanart_2.jpg、fanart_3.jpg…（不覆盖主背景 fanart.jpg）
//	演员头像 → person/<演员名>.jpg（Emby 自动读取同目录 person/ 下的本地头像）
type MetadataAssets struct {
	Enabled         bool `yaml:"enabled" json:"enabled"`                   // 总开关：关闭时完全不取附加图片
	Logo            bool `yaml:"logo" json:"logo"`                         // 是否落地 clearlogo
	Stills          bool `yaml:"stills" json:"stills"`                     // 是否落地剧照
	PersonHeadshots bool `yaml:"person_headshots" json:"person_headshots"` // 是否落地演员头像
	MaxStills       int  `yaml:"max_stills" json:"max_stills"`             // 单条目最多几张剧照，默认 3
	MaxHeadshots    int  `yaml:"max_headshots" json:"max_headshots"`       // 单条目最多几个演员头像，默认 5
}

// Library 是 BR-5 媒体库入库的调度与节流配置（W-13 入库自动化）。
type Library struct {
	// AutoIndex 控制「刮削落定 → 自动入库」（写 .strm + 落 strm_link + 推进「已入库」），默认 true。
	// 关掉后只剩 CLI 手动入库（--action index / index-batch）。
	AutoIndex bool `yaml:"auto_index" json:"auto_index"`
	// BatchIndexLimit 是批量入库（index-batch）单次处理的条目上限，0 = 不限（分批由操作者控制）。
	BatchIndexLimit int `yaml:"batch_index_limit" json:"batch_index_limit"`
	// BatchMinGapMS 是批量入库两条之间的最小间隔（毫秒），默认 1000（BR-R1 限速）。
	BatchMinGapMS int `yaml:"batch_min_gap_ms" json:"batch_min_gap_ms"`
}

type Netdisk struct {
	P115Cookie  string `yaml:"p115_cookie" json:"p115_cookie"`
	QuarkCookie string `yaml:"quark_cookie" json:"quark_cookie"`
	// P115OrganizeCID 是 115「待整理目录」的 cid（115 目录 ID，即云离线提交表单的 wp_path_id）。
	// 兜底/默认值：正常运行时在 /netdisk 页面选择目录后存入 app_setting
	// （键 netdisk.p115.dir.download / netdisk.p115.dir.inbox，优先级 app_setting > 本值）。
	// 默认 "0"（115 默认离线目录）。
	P115OrganizeCID string `yaml:"p115_organize_cid" json:"p115_organize_cid"`
}

// Playback 是播放入口（302 换链）相关配置（BR-5 方案 1+2）。
type Playback struct {
	BaseURL          string `yaml:"base_url" json:"base_url"`                   // 302 换链端点对外前缀；空则取 server.base_url + "/play"
	DefaultUA        string `yaml:"default_ua" json:"default_ua"`               // 入库/续期默认取链 UA；空则内置 Chrome UA
	DisableWriteback bool   `yaml:"disable_writeback" json:"disable_writeback"` // true = 永不回写直链（只走 302 换链），默认 true
	// InvalidAlertRatio 是直链失效比例告警阈值（0..1，默认 0.01 = 1%）。
	// 巡检每轮算一次失效比例（分母 = 检测过的链路数，即 check_result 非空），超过它落 critical 告警，
	// 回落后自动关闭（BR-5.4）。比较是严格大于（ratio > threshold），等于阈值不告警。
	//
	// 初值 0.01 经 2026-12-30 xibei16g 生产库实测复核后保持不变（BR-5 待办 #4）：
	// 当时 strm_link 182 条全部 check_result=ok（redirect 181 / direct 1），probe_record 305 条全 ok、
	// 0 条 link_invalid / resource_deleted / unknown。按二项分布「rule of three」，0/305 的 95% 上界 ≈ 0.98%，
	// 1% 正好落在上界附近；按当前 182 条规模，1 条失效 = 0.55%（不告警）、2 条 = 1.10%（告警），
	// 既能兜住「单条偶发失效」（单条由巡检降级/续期恢复处理，不升级为库级 critical），
	// 又不会放到 2% 那样需要 4 条失效才报。样本量仍小（182 条、真实探测过的仅 13 条），
	// 等库规模上来或出现真实失效后按实际分布再调。
	InvalidAlertRatio float64 `yaml:"invalid_alert_ratio" json:"invalid_alert_ratio"`
	// TrustedProxies 是可信反向代理白名单（CIDR 或单个 IP 列表；默认仅本机回环 127.0.0.1/32、::1/128）。
	// 仅当直连对端 RemoteAddr 命中白名单时才采信 X-Forwarded-Host / X-Forwarded-Proto；
	// 否则一律忽略转发头、回退 r.Host（BR-5 待办 #5）。显式写 [] 表示不信任任何代理。
	TrustedProxies []string `yaml:"trusted_proxies" json:"trusted_proxies"`
}

type Organize struct {
	Enabled         bool            `yaml:"enabled" json:"enabled"`                     // 是否启用整理调度（默认 true）
	Threshold       float64         `yaml:"threshold" json:"threshold"`                 // 匹配阈值，默认 0.5（I-1 可调）
	RulesFile       string          `yaml:"rules_file" json:"rules_file"`               // 初始分类规则文件（DB 为空时播种）
	InboxDir        string          `yaml:"inbox_dir" json:"inbox_dir"`                 // 待整理目录（相对媒体根），默认 待整理
	ScanIntervalSec int             `yaml:"scan_interval_sec" json:"scan_interval_sec"` // 扫描待整理目录间隔（秒），默认 600
	MaxSubdirDepth  int             `yaml:"max_subdir_depth" json:"max_subdir_depth"`   // 待整理目录递归扫描的最大子目录层级；0=仅顶层文件；默认 3
	Weights         OrganizeWeights `yaml:"weights" json:"weights"`                     // 候选打分权重（I-1）
	// SeriesBindings 是父栏目绑定：inbox 子目录/季目录 → TMDB 剧集（BR-3 分类规则 §2.4）。
	// 例：{path: "S02", tmdb_id: 74747, title: "坑王驾到"} 使 待整理/S02/** 直接绑定该剧集。
	SeriesBindings []OrganizeSeriesBinding `yaml:"series_bindings" json:"series_bindings"`
	// StuckThresholdSec 是「资源卡在待整理」告警阈值（秒）：条目在待整理目录停留超过该时长触发 warning，默认 3600。
	StuckThresholdSec int `yaml:"stuck_threshold_sec" json:"stuck_threshold_sec"`
}

// OrganizeSeriesBinding 是父栏目绑定配置（路径相对 organize.inbox_dir）。
type OrganizeSeriesBinding struct {
	Path     string   `yaml:"path" json:"path"`         // inbox 子目录/季目录，如 "S02" 或 "S02/天残岭"
	TMDBID   int64    `yaml:"tmdb_id" json:"tmdb_id"`   // TMDB TV ID
	Title    string   `yaml:"title" json:"title"`       // 剧名
	Year     int      `yaml:"year" json:"year"`         // 首播年（可选）
	Season   int      `yaml:"season" json:"season"`     // 季号兜底（可选）
	Language string   `yaml:"language" json:"language"` // 原始语言码（可选，详情不可用时分类用）
	Country  string   `yaml:"country" json:"country"`   // 国家码（可选）
	Genres   []string `yaml:"genres" json:"genres"`     // 类型（可选）
}

// OrganizeWeights 是匹配候选打分权重（零值字段用缺省值）。
type OrganizeWeights struct {
	Exact        float64 `yaml:"exact" json:"exact"`                 // 标题完全匹配，默认 1.0
	Contains     float64 `yaml:"contains" json:"contains"`           // 标题包含，默认 0.45（< 阈值 0.5，防误配）
	Other        float64 `yaml:"other" json:"other"`                 // 都不命中，默认 0.2
	YearMatch    float64 `yaml:"year_match" json:"year_match"`       // 年份一致，默认 0.2
	YearMismatch float64 `yaml:"year_mismatch" json:"year_mismatch"` // 年份冲突，默认 -0.6（仅 movie 生效；series 不扣年份）
}

// Patrol 是 BR-5 步骤 5 的低频巡检与外部请求节流配置（BR-R1：单并发 + 抖动 + 失败退避）。
type Patrol struct {
	Enabled       bool    `yaml:"enabled" json:"enabled"`                 // 是否启用巡检调度（默认 true）
	IntervalSec   int     `yaml:"interval_sec" json:"interval_sec"`       // 巡检轮间隔（秒），默认 600
	Sample        int     `yaml:"sample" json:"sample"`                   // 每轮抽检条目数，默认 2
	MinGapMS      int     `yaml:"min_gap_ms" json:"min_gap_ms"`           // 两次外部请求最小间隔（毫秒），默认 1500
	Jitter        float64 `yaml:"jitter" json:"jitter"`                   // 间隔/退避抖动比例 0..1，默认 0.3
	BackoffBaseMS int     `yaml:"backoff_base_ms" json:"backoff_base_ms"` // 首次失败退避（毫秒），默认 30000
	BackoffMaxMS  int     `yaml:"backoff_max_ms" json:"backoff_max_ms"`   // 退避上限（毫秒），默认 600000
}

// Transfer 是 BR-2 转存服务的限速 / 重试 / 分片参数（115 风控保守值，非官方阈值）。
type Transfer struct {
	BackoffSec      []int  `yaml:"backoff_sec" json:"backoff_sec"`             // 失败退避序列（秒），默认 60/120/240/480
	MaxAttempts     int    `yaml:"max_attempts" json:"max_attempts"`           // 最大尝试次数，默认 4
	MinWriteGapMS   int    `yaml:"min_write_gap_ms" json:"min_write_gap_ms"`   // 写操作最小间隔（毫秒），默认 3000
	MinReadGapMS    int    `yaml:"min_read_gap_ms" json:"min_read_gap_ms"`     // 只读业务请求最小间隔（毫秒），默认 1000
	ReadConcurrency int    `yaml:"read_concurrency" json:"read_concurrency"`   // 只读并发上限，默认 1
	PartSizeMB      int    `yaml:"part_size_mb" json:"part_size_mb"`           // 分片大小（MB），默认 4
	QuarkTempDir    string `yaml:"quark_temp_dir" json:"quark_temp_dir"`       // 夸克中转目录，默认 /pandanexus-transfer
	PollIntervalSec int    `yaml:"poll_interval_sec" json:"poll_interval_sec"` // worker 轮询间隔（秒），默认 30
	// NightWindow 是夜间执行窗口（"HH:MM-HH:MM"，支持跨午夜如 "23:00-06:00"；
	// 判定时区见 NightWindowTZ）：
	// 窗口外 worker 不启动新任务（任务留 pending，到点自动开始）；空 = 不限制（默认）。
	NightWindow string `yaml:"night_window" json:"night_window"`
	// NightWindowTZ 是夜间窗口的判定时区（IANA 名如 "Asia/Shanghai"；空 = 服务器本地时区）。
	// 服务器多为 UTC，写 "02:00-08:00" 时应同时指定该时区，否则按 UTC 判定。
	NightWindowTZ string `yaml:"night_window_tz" json:"night_window_tz"`
	// CrossPanFailThreshold 是「跨盘复制失败」告警阈值：连续失败达到该次数触发 warning，默认 3。
	CrossPanFailThreshold int `yaml:"crosspan_fail_threshold" json:"crosspan_fail_threshold"`
}

// Default 返回缺省配置。
// 其中 Playback.InvalidAlertRatio 初值 0.01（1%），实测复核依据见 Playback.InvalidAlertRatio 注释。
func Default() Config {
	return Config{
		Server:   Server{Addr: "127.0.0.1:8080"},
		Data:     Data{Dir: "/opt/pandanexus/data"},
		Media:    Media{Root: "/opt/pandanexus/media"},
		Emby:     Emby{Prewarm: true},
		TMDB:     TMDB{Lang: "zh-CN", FallbackLang: "en-US"},
		Netdisk:  Netdisk{P115OrganizeCID: "0"},
		Playback: Playback{InvalidAlertRatio: 0.01, DisableWriteback: true, TrustedProxies: DefaultTrustedProxies()},
		Organize: Organize{
			Enabled: true, Threshold: 0.5, InboxDir: "待整理", ScanIntervalSec: 600, MaxSubdirDepth: 3,
			StuckThresholdSec: 3600,
			Weights:           OrganizeWeights{Exact: 1.0, Contains: 0.45, Other: 0.2, YearMatch: 0.2, YearMismatch: -0.6},
		},
		Patrol: Patrol{
			Enabled: true, IntervalSec: 600, Sample: 2,
			MinGapMS: 1500, Jitter: 0.3, BackoffBaseMS: 30000, BackoffMaxMS: 600000,
		},
		Transfer: Transfer{
			BackoffSec: []int{60, 120, 240, 480}, MaxAttempts: 4, MinWriteGapMS: 3000, MinReadGapMS: 1000,
			ReadConcurrency: 1, PartSizeMB: 4, QuarkTempDir: "/pandanexus-transfer", PollIntervalSec: 30,
			CrossPanFailThreshold: 3,
		},
		Search: Search{TimeoutSec: 20, AnimeTimeoutSec: 6, SourceProbeIntervalSec: 1800, SourceReviveIntervalSec: 7200, AutoDisableAfterHours: 24, AutoDisableFailCount: 20, SourceProbeKeyword: "1080p", HistoryDays: 90, Sources: DefaultSearchSources()},
		// Proxy 的 URL/Routes 在下面统一设置（出网代理 + 域名分流 + mihomo 控制口）
		Metadata: Metadata{
			Enabled: true, ScrapeOnOrganize: true,
			MinGapMS: 800, Jitter: 0.5, BackoffBaseMS: 20000, BackoffMaxMS: 600000,
			FailThreshold: 3, MaxImageMB: 10, ResumeIntervalSec: 300, BatchLimit: 200,
			EmbyRefreshMinGapSec: 300,
			// 附加图片默认全部关闭（BR-4 §3 可选落地项）；只给数量上限的缺省值。
			Assets: MetadataAssets{MaxStills: 3, MaxHeadshots: 5},
		},
		Library: Library{AutoIndex: true, BatchIndexLimit: 0, BatchMinGapMS: 1000},
		Guard:   Guard{Enabled: true, IntervalSec: 60},
		Report: Report{
			RawRetentionDays:     DefaultReportRawRetentionDays,
			SummaryRetentionDays: DefaultReportSummaryRetentionDays,
			MaxTotalBytes:        DefaultReportMaxTotalBytes,
		},
		Health: Health{
			Enabled:               true,
			AliveIntervalSec:      60,
			FunctionIntervalSec:   300,
			DeepIntervalSec:       600,
			BackoffBaseSec:        30,
			BackoffMaxSec:         600,
			ProbeTimeoutSec:       8,
			FailAlertThreshold:    2,
			RecordRetentionDays:   30,
			InvalidRatioThreshold: 0.01,
			FailedTaskThreshold:   5,
			OrganizeStuckMinutes:  60,
		},
		Capacity: Capacity{
			Enabled: true, Interval: DefaultCapacityInterval, QuotaTTL: DefaultCapacityQuotaTTL,
			DiskWarnPercent: 80, DiskCriticalPercent: 90, QuotaProbe: QuotaProbe{P115: false, Quark: false},
		},
		Notifier: Notifier{AstrBot: AstrBot{
			Enabled: false, BaseURL: "http://127.0.0.1:16185", TimeoutSec: 15,
		}},
		Proxy: Proxy{
			URL: "", Routes: DefaultProxyRoutes(),
			Controller: "http://127.0.0.1:9090", Group: "自动选择",
			ProbeURL:        "https://api.themoviedb.org/3/configuration",
			ProbeTimeoutSec: 8, RecoverAttempts: 3,
		},
		Upstream: Upstream{
			Enabled: true, IntervalHours: 24,
			Feeds: DefaultUpstreamFeeds(),
		},
	}
}

// Load 读取 config.yaml 并套用缺省值与校验。
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: 读取 %s: %w", path, err)
	}
	c := Default()
	if err := yaml.Unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("config: 解析 %s: %w", path, err)
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// ApplyDefaults 补齐空字段。
func (c *Config) ApplyDefaults() {
	d := Default()
	if strings.TrimSpace(c.Server.Addr) == "" {
		c.Server.Addr = d.Server.Addr
	}
	if strings.TrimSpace(c.Data.Dir) == "" {
		c.Data.Dir = d.Data.Dir
	}
	if strings.TrimSpace(c.Media.Root) == "" {
		c.Media.Root = d.Media.Root
	}
	if strings.TrimSpace(c.TMDB.Lang) == "" {
		c.TMDB.Lang = d.TMDB.Lang
	}
	if strings.TrimSpace(c.TMDB.FallbackLang) == "" {
		c.TMDB.FallbackLang = d.TMDB.FallbackLang
	}
	if c.Organize.Threshold <= 0 {
		c.Organize.Threshold = d.Organize.Threshold
	}
	if strings.TrimSpace(c.Organize.InboxDir) == "" {
		c.Organize.InboxDir = d.Organize.InboxDir
	}
	if c.Organize.ScanIntervalSec <= 0 {
		c.Organize.ScanIntervalSec = d.Organize.ScanIntervalSec
	}
	// 递归扫描深度：未写（零值 0）= 默认 3；显式写负数（如 -1）= 仅顶层文件（归一为 0）。
	if c.Organize.MaxSubdirDepth < 0 {
		c.Organize.MaxSubdirDepth = 0
	} else if c.Organize.MaxSubdirDepth == 0 {
		c.Organize.MaxSubdirDepth = d.Organize.MaxSubdirDepth
	}
	// 权重：全零 → 整套缺省；部分零值（如 year_mismatch=0 显式关闭）保持原值，仅在全零时回退。
	if c.Organize.Weights == (OrganizeWeights{}) {
		c.Organize.Weights = d.Organize.Weights
	}
	if strings.TrimSpace(c.Netdisk.P115OrganizeCID) == "" {
		c.Netdisk.P115OrganizeCID = d.Netdisk.P115OrganizeCID
	}
	c.Netdisk.P115OrganizeCID = strings.TrimSpace(c.Netdisk.P115OrganizeCID)
	if strings.TrimSpace(c.Emby.MediaMount) == "" {
		c.Emby.MediaMount = "/media"
	}
	if c.Patrol.IntervalSec <= 0 {
		c.Patrol.IntervalSec = d.Patrol.IntervalSec
	}
	if c.Patrol.Sample <= 0 {
		c.Patrol.Sample = d.Patrol.Sample
	}
	if c.Patrol.MinGapMS <= 0 {
		c.Patrol.MinGapMS = d.Patrol.MinGapMS
	}
	if c.Patrol.Jitter <= 0 {
		c.Patrol.Jitter = d.Patrol.Jitter
	}
	if c.Patrol.BackoffBaseMS <= 0 {
		c.Patrol.BackoffBaseMS = d.Patrol.BackoffBaseMS
	}
	if c.Patrol.BackoffMaxMS <= 0 {
		c.Patrol.BackoffMaxMS = d.Patrol.BackoffMaxMS
	}
	if c.Search.TimeoutSec <= 0 {
		c.Search.TimeoutSec = d.Search.TimeoutSec
	}
	if c.Search.AnimeTimeoutSec <= 0 {
		c.Search.AnimeTimeoutSec = d.Search.AnimeTimeoutSec
	}
	if c.Search.SourceProbeIntervalSec < 0 {
		c.Search.SourceProbeIntervalSec = 0 // 显式 0 或负数表示关闭后台巡检
	}
	if c.Search.SourceReviveIntervalSec <= 0 {
		c.Search.SourceReviveIntervalSec = d.Search.SourceReviveIntervalSec
	}
	if c.Search.AutoDisableAfterHours <= 0 {
		c.Search.AutoDisableAfterHours = d.Search.AutoDisableAfterHours
	}
	if c.Search.AutoDisableFailCount <= 0 {
		c.Search.AutoDisableFailCount = d.Search.AutoDisableFailCount
	}
	if c.Search.SourceProbeKeyword == "" {
		c.Search.SourceProbeKeyword = d.Search.SourceProbeKeyword
	}
	// proxy.routes：nil = 未配置 → 用缺省清单；显式空数组 = 关闭分流（全部直连）。
	if c.Proxy.Routes == nil {
		c.Proxy.Routes = d.Proxy.Routes
	}
	seenRoute := map[string]bool{}
	routes := make([]string, 0, len(c.Proxy.Routes))
	for _, r := range c.Proxy.Routes {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" || seenRoute[r] {
			continue
		}
		seenRoute[r] = true
		routes = append(routes, r)
	}
	c.Proxy.Routes = routes
	// search.history_days 不在这里回填：Default() 已给 90，Load 未配置时自然保持 90；
	// 显式配 0/负数表示「不清理」，回填会破坏该语义（见 Search.HistoryDays 注释）。
	if c.Metadata.MinGapMS <= 0 {
		c.Metadata.MinGapMS = d.Metadata.MinGapMS
	}
	if c.Metadata.Jitter <= 0 {
		c.Metadata.Jitter = d.Metadata.Jitter
	}
	if c.Metadata.BackoffBaseMS <= 0 {
		c.Metadata.BackoffBaseMS = d.Metadata.BackoffBaseMS
	}
	if c.Metadata.BackoffMaxMS <= 0 {
		c.Metadata.BackoffMaxMS = d.Metadata.BackoffMaxMS
	}
	if c.Metadata.FailThreshold <= 0 {
		c.Metadata.FailThreshold = d.Metadata.FailThreshold
	}
	if c.Metadata.MaxImageMB <= 0 {
		c.Metadata.MaxImageMB = d.Metadata.MaxImageMB
	}
	if c.Metadata.ResumeIntervalSec <= 0 {
		c.Metadata.ResumeIntervalSec = d.Metadata.ResumeIntervalSec
	}
	if c.Metadata.BatchLimit <= 0 {
		c.Metadata.BatchLimit = d.Metadata.BatchLimit
	}
	if c.Metadata.EmbyRefreshMinGapSec <= 0 {
		c.Metadata.EmbyRefreshMinGapSec = d.Metadata.EmbyRefreshMinGapSec
	}
	// 附加图片的数量上限：未配置（或写了 0/负数）用缺省值；
	// 开关本身不回填——默认就是关闭（保持既有部署行为不变）。
	if c.Metadata.Assets.MaxStills <= 0 {
		c.Metadata.Assets.MaxStills = d.Metadata.Assets.MaxStills
	}
	if c.Metadata.Assets.MaxHeadshots <= 0 {
		c.Metadata.Assets.MaxHeadshots = d.Metadata.Assets.MaxHeadshots
	}
	// library.batch_index_limit 不回填：0 = 不限，回填会破坏该语义。
	if c.Library.BatchMinGapMS <= 0 {
		c.Library.BatchMinGapMS = d.Library.BatchMinGapMS
	}
	if c.Guard.IntervalSec <= 0 {
		c.Guard.IntervalSec = d.Guard.IntervalSec
	}
	if c.Health.AliveIntervalSec <= 0 {
		c.Health.AliveIntervalSec = d.Health.AliveIntervalSec
	}
	if c.Health.FunctionIntervalSec <= 0 {
		c.Health.FunctionIntervalSec = d.Health.FunctionIntervalSec
	}
	if c.Health.DeepIntervalSec <= 0 {
		c.Health.DeepIntervalSec = d.Health.DeepIntervalSec
	}
	if c.Health.BackoffBaseSec <= 0 {
		c.Health.BackoffBaseSec = d.Health.BackoffBaseSec
	}
	if c.Health.BackoffMaxSec <= 0 {
		c.Health.BackoffMaxSec = d.Health.BackoffMaxSec
	}
	if c.Health.ProbeTimeoutSec <= 0 {
		c.Health.ProbeTimeoutSec = d.Health.ProbeTimeoutSec
	}
	if c.Health.FailAlertThreshold <= 0 {
		c.Health.FailAlertThreshold = d.Health.FailAlertThreshold
	}
	// health.record_retention_days 不在这里回填：Default() 已给 30，Load 未配置时自然保持 30；
	// 显式配 0/负数表示「不清理」，回填会破坏该语义（与 search.history_days 同口径）。
	// report.* 同理不回填：Default() 已给 7/90/200MB；显式 0/负数表示不清理 / 不限总量，
	// 由 Report.RetentionDurations() 映射成 report.Config 的负值（0 在 report 包里是「用默认值」）。
	if c.Health.InvalidRatioThreshold <= 0 {
		c.Health.InvalidRatioThreshold = d.Health.InvalidRatioThreshold
	}
	if c.Health.FailedTaskThreshold <= 0 {
		c.Health.FailedTaskThreshold = d.Health.FailedTaskThreshold
	}
	if c.Health.OrganizeStuckMinutes <= 0 {
		c.Health.OrganizeStuckMinutes = d.Health.OrganizeStuckMinutes
	}
	if c.Capacity.Interval <= 0 {
		c.Capacity.Interval = d.Capacity.Interval
	}
	if c.Capacity.QuotaTTL <= 0 {
		c.Capacity.QuotaTTL = d.Capacity.QuotaTTL
	}
	if c.Capacity.DiskWarnPercent <= 0 {
		c.Capacity.DiskWarnPercent = d.Capacity.DiskWarnPercent
	}
	if c.Capacity.DiskCriticalPercent <= 0 {
		c.Capacity.DiskCriticalPercent = d.Capacity.DiskCriticalPercent
	}
	if strings.TrimSpace(c.Notifier.AstrBot.BaseURL) == "" {
		c.Notifier.AstrBot.BaseURL = d.Notifier.AstrBot.BaseURL
	}
	if strings.TrimSpace(c.Proxy.Controller) == "" {
		c.Proxy.Controller = d.Proxy.Controller
	}
	if strings.TrimSpace(c.Proxy.Group) == "" {
		c.Proxy.Group = d.Proxy.Group
	}
	if strings.TrimSpace(c.Proxy.ProbeURL) == "" {
		c.Proxy.ProbeURL = d.Proxy.ProbeURL
	}
	if c.Proxy.ProbeTimeoutSec <= 0 {
		c.Proxy.ProbeTimeoutSec = d.Proxy.ProbeTimeoutSec
	}
	if c.Proxy.RecoverAttempts <= 0 {
		c.Proxy.RecoverAttempts = d.Proxy.RecoverAttempts
	}
	if c.Notifier.AstrBot.TimeoutSec <= 0 {
		c.Notifier.AstrBot.TimeoutSec = d.Notifier.AstrBot.TimeoutSec
	}
	if len(c.Search.Sources) == 0 {
		c.Search.Sources = d.Search.Sources
	}
	if c.Upstream.IntervalHours <= 0 {
		c.Upstream.IntervalHours = d.Upstream.IntervalHours
	}
	if len(c.Upstream.Feeds) == 0 {
		c.Upstream.Feeds = d.Upstream.Feeds
	}
	// 上游订阅源去重 / 规整：repo 必填，url 留空按 GitHub 默认分支 commits.atom 派生。
	seenFeed := map[string]bool{}
	feeds := make([]UpstreamFeed, 0, len(c.Upstream.Feeds))
	for _, f := range c.Upstream.Feeds {
		f.Repo = strings.TrimSpace(f.Repo)
		f.URL = strings.TrimSpace(f.URL)
		if f.Repo == "" || seenFeed[f.Repo] {
			continue
		}
		if f.URL == "" {
			f.URL = "https://github.com/" + f.Repo + "/commits.atom"
		}
		seenFeed[f.Repo] = true
		feeds = append(feeds, f)
	}
	c.Upstream.Feeds = feeds
	// 去重并补齐缺省字段（同名的后一项不覆盖前一项）。
	seen := map[string]bool{}
	out := make([]SearchSource, 0, len(c.Search.Sources))
	for _, src := range c.Search.Sources {
		src.Name = strings.TrimSpace(src.Name)
		src.Kind = strings.TrimSpace(src.Kind)
		src.URL = strings.TrimSpace(src.URL)
		if src.Name == "" || src.Kind == "" || seen[src.Name] {
			continue
		}
		seen[src.Name] = true
		out = append(out, src)
	}
	c.Search.Sources = out
}

// Validate 校验必要字段。
func (c Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.Server.Addr); err != nil {
		return fmt.Errorf("config: server.addr 非法 %q: %w", c.Server.Addr, err)
	}
	if strings.TrimSpace(c.Data.Dir) == "" {
		return fmt.Errorf("config: data.dir 不能为空")
	}
	if strings.TrimSpace(c.Media.Root) == "" {
		return fmt.Errorf("config: media.root 不能为空")
	}
	// report 留存：两层都启用时，raw 保留天数不应超过摘要（否则摘要档与 report 主记录
	// 会比对应的原始层先被清掉，回看原始值时无档可读）。任一层 <= 0（不清理）时不做此约束。
	if c.Report.RawRetentionDays > 0 && c.Report.SummaryRetentionDays > 0 &&
		c.Report.RawRetentionDays > c.Report.SummaryRetentionDays {
		return fmt.Errorf("config: report.raw_retention_days(%d) 不应大于 report.summary_retention_days(%d)",
			c.Report.RawRetentionDays, c.Report.SummaryRetentionDays)
	}
	if nw := strings.TrimSpace(c.Transfer.NightWindow); nw != "" {
		if err := validateNightWindow(nw); err != nil {
			return fmt.Errorf("config: transfer.night_window 非法: %w", err)
		}
	}
	if tz := strings.TrimSpace(c.Transfer.NightWindowTZ); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("config: transfer.night_window_tz 非法: %q", tz)
		}
	}
	// 批量入库的两个限速参数只做非负校验（0 的语义各段不同，不在此处改写）。
	if c.Library.BatchIndexLimit < 0 {
		return fmt.Errorf("config: library.batch_index_limit 非法 %d（应为 ≥0，0 = 不限）", c.Library.BatchIndexLimit)
	}
	if c.Library.BatchMinGapMS < 0 {
		return fmt.Errorf("config: library.batch_min_gap_ms 非法 %d（应为 ≥0）", c.Library.BatchMinGapMS)
	}
	// 失效比例阈值必须是 0..1 的比例值（BR-5.4）。
	// 不在 ApplyDefaults 里回填：显式写 0 表示「零容忍」，回填会破坏该语义。
	if r := c.Playback.InvalidAlertRatio; r < 0 || r > 1 {
		return fmt.Errorf("config: playback.invalid_alert_ratio 非法 %v（应为 0..1 的比例）", r)
	}
	// 可信代理白名单：CIDR 或单个 IP，非法值启动即报错（不静默忽略）。
	if _, err := ParseTrustedProxies(c.Playback.TrustedProxies); err != nil {
		return err
	}
	return nil
}

// DefaultTrustedProxies 返回可信代理白名单缺省值：仅本机回环（同机 Caddy/入口反代）。
// 公网直连客户端不命中回环，其伪造的 X-Forwarded-* 会被忽略；显式写 [] 可关闭全部信任。
func DefaultTrustedProxies() []string {
	return []string{"127.0.0.1/32", "::1/128"}
}

// ParseTrustedProxies 把可信代理白名单解析成网段列表（CIDR 或单个 IP；IPv4/IPv6；支持逗号分隔）。
// 非法项返回错误（含字段名），空项忽略。
func ParseTrustedProxies(list []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(list))
	for _, raw := range list {
		for _, part := range strings.Split(raw, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if strings.Contains(s, "/") {
				_, n, err := net.ParseCIDR(s)
				if err != nil {
					return nil, fmt.Errorf("config: playback.trusted_proxies 非法 CIDR %q: %w", s, err)
				}
				nets = append(nets, n)
				continue
			}
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("config: playback.trusted_proxies 非法 IP %q（应为 IP 或 CIDR）", s)
			}
			if ip4 := ip.To4(); ip4 != nil {
				nets = append(nets, &net.IPNet{IP: ip4, Mask: net.CIDRMask(32, 32)})
				continue
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
		}
	}
	return nets, nil
}

// ParseRemoteAddrIP 从 RemoteAddr（host:port / [ipv6]:port / 裸 IP）解析 IP，失败返回 nil。
func ParseRemoteAddrIP(remoteAddr string) net.IP {
	s := strings.TrimSpace(remoteAddr)
	if s == "" {
		return nil
	}
	host := s
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return net.ParseIP(host)
}

// IsTrustedProxyAddr 判断 remoteAddr 是否命中可信代理网段；非法地址一律 false。
func IsTrustedProxyAddr(remoteAddr string, nets []*net.IPNet) bool {
	ip := ParseRemoteAddrIP(remoteAddr)
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// validateNightWindow 校验 "HH:MM-HH:MM"（与 transfer.ParseNightWindow 同口径，配置包不依赖 transfer）。
func validateNightWindow(s string) error {
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return fmt.Errorf("格式应为 HH:MM-HH:MM，收到 %q", s)
	}
	start, err := time.Parse("15:04", strings.TrimSpace(parts[0]))
	if err != nil {
		return fmt.Errorf("起始时间应为 HH:MM（24 小时制），收到 %q", parts[0])
	}
	end, err := time.Parse("15:04", strings.TrimSpace(parts[1]))
	if err != nil {
		return fmt.Errorf("结束时间应为 HH:MM（24 小时制），收到 %q", parts[1])
	}
	if start.Equal(end) {
		return fmt.Errorf("起止时间相同: %q", s)
	}
	return nil
}

// PlayBaseURL 返回 302 换链端点的对外前缀（不含结尾 /）。
// 未单独配置 playback.base_url 时派生自 server.base_url；都没有则返回空（= 不启用换链端点）。
func (c Config) PlayBaseURL() string {
	if b := strings.TrimRight(strings.TrimSpace(c.Playback.BaseURL), "/"); b != "" {
		return b
	}
	if b := strings.TrimRight(strings.TrimSpace(c.Server.BaseURL), "/"); b != "" {
		return b + "/play"
	}
	return ""
}

// DBPath / RawDir / ReportsDir 基于 data.dir 派生。
func (c Config) DBPath() string     { return filepath.Join(c.Data.Dir, "pandanexus.db") }
func (c Config) RawDir() string     { return filepath.Join(c.Data.Dir, "raw") }
func (c Config) ReportsDir() string { return filepath.Join(c.Data.Dir, "reports") }

// EnsureDirs 创建运行所需目录（幂等）。
func (c Config) EnsureDirs() error {
	for _, d := range []string{c.Data.Dir, c.RawDir(), c.ReportsDir(), c.Media.Root} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("config: 创建目录 %s: %w", d, err)
		}
	}
	return nil
}

// Redacted 返回脱敏副本（密钥类字段一律替换为 ***），用于日志与 /api/v1/config。
func (c Config) Redacted() Config {
	out := c
	if out.Proxy.URL != "" {
		out.Proxy.URL = "***"
	}
	if out.Emby.APIKey != "" {
		out.Emby.APIKey = "***"
	}
	if out.TMDB.APIKey != "" {
		out.TMDB.APIKey = "***"
	}
	if out.Netdisk.P115Cookie != "" {
		out.Netdisk.P115Cookie = "***"
	}
	if out.Netdisk.QuarkCookie != "" {
		out.Netdisk.QuarkCookie = "***"
	}
	if out.Notifier.AstrBot.APIKey != "" {
		out.Notifier.AstrBot.APIKey = "***"
	}
	if out.Proxy.ControllerSecret != "" {
		out.Proxy.ControllerSecret = "***"
	}
	return out
}
