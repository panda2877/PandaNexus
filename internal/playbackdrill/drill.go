// Package playbackdrill 实现 BR-5 §12 的 BR-A5 / BR-A9 比例证据产出能力：
//
//   - 基线扫描（BaselineScan）：对已入库条目逐条探测 .strm 链路有效性（复用 internal/probe），
//     记录每条结果、归因分类（ok / link_invalid / resource_deleted / unknown）与元数据文件齐全性；
//   - 降级演练统计（DegradeDrill）：操作者先手工停掉中枢业务进程（保留入口网关 + Emby），
//     本工具只经统一入口 /emby 路径发起播放探测，统计成功数与可播比例（成功数 / 已入库总数，
//     门槛 ≥99%），并对失败条目归因（link_invalid / resource_deleted / entry / emby / transcode / unknown）；
//   - 报告落库：复用 internal/report（BR-11 口径）把比例统计与归因写成 report 表一条记录，
//     raw（逐条明细）与 derived（结构化摘要）归档；同一报告 id 重复落库幂等跳过。
//
// 约束：
//   - 所有外部请求都经 internal/ratelimit（单并发 + 最小间隔 + 抖动 + 指数退避），禁止全库高频（BR-R1）；
//   - 115 直链视同凭据（BR-R5）：探测结果只保留状态码/内容类型/脱敏摘要，不把直链原文写进报告或日志；
//   - 本工具不停止/重启任何服务（停中枢由操作者手工执行），也不修改媒体库条目状态或 Emby 配置。
package playbackdrill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/library"
	"pandanexus/internal/probe"
	"pandanexus/internal/ratelimit"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// 归因分类。
const (
	AttrOK              = "ok"
	AttrLinkInvalid     = "link_invalid"     // 直链过期/签名/鉴权失败（401/403）
	AttrResourceDeleted = "resource_deleted" // 资源被删除（404/410）
	AttrEntry           = "entry"            // 入口/网关/换链端点问题
	AttrEmby            = "emby"             // Emby 侧问题（未收录 / 鉴权 / 错误页 / 5xx）
	AttrTranscode       = "transcode"        // 转码设置导致返回非原始媒体内容
	AttrUnknown         = "unknown"          // 网络/超时/其他
)

// 证据模式（同时用作报告 id 前缀与 summary.mode）。
const (
	ModeBaseline = "baseline"
	ModeDrill    = "degrade_drill"
)

// DefaultThreshold 是 BR-A5 / BR-A9 的可播比例门槛（≥99%）。
const DefaultThreshold = 0.99

// Config 是证据产出服务的参数。
type Config struct {
	Root           string // 媒体库根目录（.strm 文件所在）
	DefaultUA      string // 缺省探测 UA
	EntryBaseURL   string // 统一入口基地址（不含 /emby），如 http://127.0.0.1:8080
	EmbyAPIKey     string // Emby API Key（凭据：不进日志/报告）
	EmbyMediaMount string // Emby 容器内挂载 media.root 的前缀，默认 /media
	Limiter        *ratelimit.Limiter
	Now            func() time.Time
	Threshold      float64

	// 以下为测试注入点（nil = 真实实现）。
	ProbeURL      func(ctx context.Context, rawURL, ua string) probe.LinkResult
	DoEntry       func(ctx context.Context, rawURL, ua string) EntryResponse
	ListEmbyItems func(ctx context.Context) ([]EmbyItem, error)
}

// EntryResponse 是入口请求（不跟随重定向）的观测结果。
// Location 可能含直链，只在进程内用于下一步探测，绝不写入报告/日志。
type EntryResponse struct {
	Status      int
	Location    string
	ContentType string
	BodyPrefix  string
	Err         string
}

// EmbyItem 是 Emby 条目（id 与媒体路径）。
type EmbyItem struct {
	ID   string
	Path string
}

// Service 是比例证据产出服务。
type Service struct {
	st  *store.Store
	rep *report.Service
	cfg Config
}

// New 构造证据服务；st / rep 可为 nil（仅做计算不落库，测试用）。
func New(st *store.Store, rep *report.Service, cfg Config) *Service {
	if cfg.DefaultUA == "" {
		cfg.DefaultUA = probe.DefaultOptions().UA
	}
	if cfg.EmbyMediaMount == "" {
		cfg.EmbyMediaMount = "/media"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Threshold <= 0 {
		cfg.Threshold = DefaultThreshold
	}
	if cfg.Limiter == nil {
		cfg.Limiter = ratelimit.New(ratelimit.DefaultConfig())
	}
	if cfg.ProbeURL == nil {
		cfg.ProbeURL = defaultProbeURL
	}
	if cfg.DoEntry == nil {
		cfg.DoEntry = defaultDoEntry
	}
	return &Service{st: st, rep: rep, cfg: cfg}
}

// NewLimiter 按巡检同口径的节流参数构造限速器（单并发 + 最小间隔 + 抖动 + 指数退避）。
func NewLimiter(p config.Patrol) *ratelimit.Limiter {
	base := ratelimit.DefaultConfig()
	if p.MinGapMS > 0 {
		base.MinGap = time.Duration(p.MinGapMS) * time.Millisecond
	}
	if p.Jitter > 0 {
		base.Jitter = p.Jitter
	}
	if p.BackoffBaseMS > 0 {
		base.BackoffBase = time.Duration(p.BackoffBaseMS) * time.Millisecond
	}
	if p.BackoffMaxMS > 0 {
		base.BackoffMax = time.Duration(p.BackoffMaxMS) * time.Millisecond
	}
	return ratelimit.New(base)
}

// Options 是一次证据产出的选项。
type Options struct {
	Limit     int     // 0/-1 = 全量；>0 = 抽样前 N 条（按上次检测时间最旧优先）
	RunID     string  // 可选：固定报告 id（幂等重跑用）
	Threshold float64 // 0 = 用 Config.Threshold（默认 0.99）
}

// RatioStats 是比例统计与门槛判定。
type RatioStats struct {
	IndexedTotal int            `json:"indexed_total"` // 已入库总数（分母，BR-5 §12 口径）
	Sampled      int            `json:"sampled"`       // 实际探测条数
	Success      int            `json:"success"`       // 可播/有效条数
	Failed       int            `json:"failed"`
	SuccessRatio float64        `json:"success_ratio"` // Success / IndexedTotal
	SampleRatio  float64        `json:"sample_ratio"`  // Success / Sampled
	Threshold    float64        `json:"threshold"`
	Passed       bool           `json:"passed"`
	SampledOnly  bool           `json:"sampled_only"`
	Counts       map[string]int `json:"counts"` // 归因分类计数
}

// ItemResult 是单条证据结果。
type ItemResult struct {
	MediaItemID int64  `json:"media_item_id"`
	Target      string `json:"target"`
	Title       string `json:"title,omitempty"`
	Attribution string `json:"attribution"`
	Detail      string `json:"detail,omitempty"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	Status      int    `json:"status,omitempty"`
	StrmPresent bool   `json:"strm_present,omitempty"` // 基线：.strm 文件存在且非空
	NFOPresent  bool   `json:"nfo_present,omitempty"`  // 基线：同目录 .nfo 元数据存在
	Raw         string `json:"raw,omitempty"`          // 脱敏原始摘要（不含直链原文）
}

// EvidenceReport 是一次基线扫描或降级演练的结果。
type EvidenceReport struct {
	Mode            string       `json:"mode"`
	ReportID        string       `json:"report_id"`
	StartedAt       string       `json:"started_at"`
	ElapsedMS       int64        `json:"elapsed_ms"`
	Ratio           RatioStats   `json:"ratio"`
	Items           []ItemResult `json:"items"`
	SkippedExisting bool         `json:"skipped_existing,omitempty"` // 幂等：报告已存在，未重复落库
}

// ComputeRatio 计算比例统计与门槛判定（BR-5 §12：可播比例 = 成功数 / 已入库总数，门槛 ≥99%）。
func ComputeRatio(indexedTotal, sampled, success int, counts map[string]int, threshold float64) RatioStats {
	if threshold <= 0 {
		threshold = DefaultThreshold
	}
	if counts == nil {
		counts = map[string]int{}
	}
	stats := RatioStats{
		IndexedTotal: indexedTotal,
		Sampled:      sampled,
		Success:      success,
		Failed:       sampled - success,
		Threshold:    threshold,
		SampledOnly:  sampled < indexedTotal,
		Counts:       counts,
	}
	if stats.Failed < 0 {
		stats.Failed = 0
	}
	if indexedTotal > 0 {
		stats.SuccessRatio = float64(success) / float64(indexedTotal)
	}
	if sampled > 0 {
		stats.SampleRatio = float64(success) / float64(sampled)
	}
	// 浮点容差：99/100 与字面量 0.99 的表示误差不应把达标判成不达标。
	stats.Passed = indexedTotal > 0 && stats.SuccessRatio+1e-9 >= threshold
	return stats
}

// BaselineScan 对已入库集合做基线扫描：逐条探测 .strm 链路有效性并记录归因分类与元数据文件齐全性。
// 只读探测，不修改媒体库条目状态与 strm_link 检测结果；结果落一条 BR-11 report 记录。
func (s *Service) BaselineScan(ctx context.Context, opt Options) (EvidenceReport, error) {
	if s.st == nil {
		return EvidenceReport{}, errors.New("playbackdrill: 基线扫描需要数据库")
	}
	threshold := s.threshold(opt.Threshold)
	started := s.cfg.Now().UTC()
	start := time.Now()

	rows, err := s.st.ListIndexedLinks(ctx, library.StateIndexed, opt.Limit)
	if err != nil {
		return EvidenceReport{}, err
	}
	total, err := s.st.CountMediaItemsInStates(ctx, library.StateIndexed)
	if err != nil {
		return EvidenceReport{}, err
	}

	counts := initCounts(AttrOK, AttrLinkInvalid, AttrResourceDeleted, AttrUnknown)
	results := make([]ItemResult, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return EvidenceReport{}, err
		}
		res := s.baselineRow(ctx, row)
		counts[res.Attribution]++
		results = append(results, res)
	}
	success := counts[AttrOK]
	stats := ComputeRatio(total, len(results), success, counts, threshold)
	elapsed := time.Since(start).Milliseconds()

	reportID := opt.RunID
	if reportID == "" {
		reportID = ModeBaseline + "-" + started.Format("20060102T150405")
	}
	rep := EvidenceReport{
		Mode:      ModeBaseline,
		ReportID:  reportID,
		StartedAt: started.Format(time.RFC3339),
		ElapsedMS: elapsed,
		Ratio:     stats,
		Items:     results,
	}
	skipped, err := s.persistEvidence(ctx, rep, "baseline_probe", map[string]any{})
	if err != nil {
		return rep, err
	}
	rep.SkippedExisting = skipped
	return rep, nil
}

// baselineRow 探测单条已入库条目：读取 .strm 内容做只读探测，分类归因，不写库。
func (s *Service) baselineRow(ctx context.Context, row store.IndexedLinkRow) ItemResult {
	res := ItemResult{
		MediaItemID: row.MediaItemID,
		Target:      targetOf(row),
		Title:       row.Title,
	}
	t0 := time.Now()
	// 元数据文件齐全性：.strm 存在且非空；同目录 .nfo 是否存在。
	var target string
	if strings.TrimSpace(row.StrmRelPath) != "" && strings.TrimSpace(s.cfg.Root) != "" {
		p := filepath.Join(s.cfg.Root, row.StrmRelPath)
		if b, err := os.ReadFile(p); err == nil {
			target = strings.TrimSpace(string(b))
			res.StrmPresent = target != ""
		}
		nfo := filepath.Join(s.cfg.Root, strings.TrimSuffix(row.StrmRelPath, ".strm")+".nfo")
		if fi, err := os.Stat(nfo); err == nil && !fi.IsDir() {
			res.NFOPresent = true
		}
	}
	if target == "" {
		res.Attribution = AttrUnknown
		res.Detail = "缺少可探测的 .strm（strm 缺失或为空）"
		res.ElapsedMS = time.Since(t0).Milliseconds()
		return res
	}
	if strings.HasPrefix(target, "/") && strings.TrimSpace(s.cfg.EntryBaseURL) != "" {
		target = strings.TrimRight(s.cfg.EntryBaseURL, "/") + target
	}
	ua := row.PlayerUA
	if ua == "" {
		ua = s.cfg.DefaultUA
	}
	var lr probe.LinkResult
	lerr := s.cfg.Limiter.Do(ctx, func() error {
		lr = s.cfg.ProbeURL(ctx, target, ua)
		if lr.Err != "" {
			// 网络/超时算一次失败，触发限速器指数退避（BR-R1）。
			return errors.New("probe failed")
		}
		return nil
	})
	if lerr != nil && ctx.Err() != nil {
		res.Attribution = AttrUnknown
		res.Detail = "上下文取消"
		res.ElapsedMS = time.Since(t0).Milliseconds()
		return res
	}
	res.ElapsedMS = time.Since(t0).Milliseconds()
	res.Status = lr.Status
	res.Attribution = classifyLinkResult(lr)
	res.Detail = detailOf(lr)
	res.Raw = rawOf(lr)
	return res
}

// DegradeDrill 做降级演练统计：经统一入口 /emby 路径逐条发起播放探测并归因。
// 前提由操作者保证：已手工停掉中枢业务进程，保留入口网关 + Emby；本函数不会停/启任何服务。
func (s *Service) DegradeDrill(ctx context.Context, opt Options) (EvidenceReport, error) {
	if s.st == nil {
		return EvidenceReport{}, errors.New("playbackdrill: 降级演练需要数据库")
	}
	if strings.TrimSpace(s.cfg.EntryBaseURL) == "" {
		return EvidenceReport{}, errors.New("playbackdrill: 缺少入口基地址（--entry 或 server.base_url/server.addr）")
	}
	threshold := s.threshold(opt.Threshold)
	started := s.cfg.Now().UTC()
	start := time.Now()

	rows, err := s.st.ListIndexedLinks(ctx, library.StateIndexed, opt.Limit)
	if err != nil {
		return EvidenceReport{}, err
	}
	total, err := s.st.CountMediaItemsInStates(ctx, library.StateIndexed)
	if err != nil {
		return EvidenceReport{}, err
	}
	// 通过统一入口拉一次 Emby 条目清单，建立 strm_rel_path → Emby item id 映射。
	embyItems, err := s.embyItems(ctx)
	if err != nil {
		return EvidenceReport{}, err
	}
	byRel := map[string]string{}
	for _, it := range embyItems {
		rel, ok := s.strmRelFromEmbyPath(it.Path)
		if !ok {
			continue
		}
		if _, dup := byRel[rel]; !dup {
			byRel[rel] = it.ID
		}
	}

	counts := initCounts(AttrOK, AttrLinkInvalid, AttrResourceDeleted, AttrEntry, AttrEmby, AttrTranscode, AttrUnknown)
	results := make([]ItemResult, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return EvidenceReport{}, err
		}
		res := s.drillRow(ctx, row, byRel)
		counts[res.Attribution]++
		results = append(results, res)
	}
	success := counts[AttrOK]
	stats := ComputeRatio(total, len(results), success, counts, threshold)
	elapsed := time.Since(start).Milliseconds()

	reportID := opt.RunID
	if reportID == "" {
		reportID = "drill-" + started.Format("20060102T150405")
	}
	rep := EvidenceReport{
		Mode:      ModeDrill,
		ReportID:  reportID,
		StartedAt: started.Format(time.RFC3339),
		ElapsedMS: elapsed,
		Ratio:     stats,
		Items:     results,
	}
	skipped, err := s.persistEvidence(ctx, rep, "drill_play", map[string]any{
		"entry": strings.TrimRight(s.cfg.EntryBaseURL, "/") + "/emby",
	})
	if err != nil {
		return rep, err
	}
	rep.SkippedExisting = skipped
	return rep, nil
}

// drillRow 经入口 /emby 探测单条条目：Emby 映射 → 入口拉流（拦截 302）→ /play 换链 → CDN 校验。
func (s *Service) drillRow(ctx context.Context, row store.IndexedLinkRow, byRel map[string]string) (res ItemResult) {
	res = ItemResult{
		MediaItemID: row.MediaItemID,
		Target:      targetOf(row),
		Title:       row.Title,
	}
	t0 := time.Now()
	defer func() { res.ElapsedMS = time.Since(t0).Milliseconds() }()

	if strings.TrimSpace(row.StrmRelPath) == "" {
		res.Attribution = AttrUnknown
		res.Detail = "缺少 strm_rel_path，无法映射 Emby 条目"
		return res
	}
	itemID, ok := byRel[row.StrmRelPath]
	if !ok {
		res.Attribution = AttrEmby
		res.Detail = "Emby 未收录该条目"
		return res
	}
	ua := row.PlayerUA
	if ua == "" {
		ua = s.cfg.DefaultUA
	}
	streamURL := s.embyBase() + "/Videos/" + url.PathEscape(itemID) +
		"/stream?static=true&MediaSourceId=" + url.QueryEscape(itemID)
	resp, ok := s.entryGet(ctx, streamURL, ua)
	if !ok {
		res.Attribution = AttrEntry
		res.Detail = "入口不可达（网络/超时）"
		return res
	}
	res.Status = resp.Status
	if resp.Err != "" {
		res.Attribution = AttrEntry
		res.Detail = "入口请求失败（网络/超时）"
		return res
	}

	// 1) 入口层直链拦截：302 → /play/<pickcode> 或直接 302 → CDN。
	if isRedirect(resp.Status) {
		loc := resolveLocation(streamURL, resp.Location)
		if loc == "" {
			res.Attribution = AttrEntry
			res.Detail = fmt.Sprintf("入口返回 %d 但缺少 Location", resp.Status)
			return res
		}
		u, perr := url.Parse(loc)
		if perr != nil {
			res.Attribution = AttrEntry
			res.Detail = "入口 Location 非法"
			return res
		}
		if strings.HasPrefix(u.Path, "/play/") {
			// 换链端点：再请求一次 /play/<pickcode>（客户端带自己的 UA 直连换链）。
			playResp, ok := s.entryGet(ctx, loc, ua)
			if !ok {
				res.Attribution = AttrEntry
				res.Detail = "入口 /play 不可达（网络/超时）"
				return res
			}
			res.Status = playResp.Status
			if playResp.Err != "" {
				res.Attribution = AttrEntry
				res.Detail = "入口 /play 请求失败（网络/超时）"
				return res
			}
			if isRedirect(playResp.Status) {
				cdn := resolveLocation(loc, playResp.Location)
				if cdn == "" {
					res.Attribution = AttrEntry
					res.Detail = fmt.Sprintf("/play 返回 %d 但缺少 Location", playResp.Status)
					return res
				}
				attr, status, detail, raw := s.probeCDN(ctx, cdn, ua)
				res.Attribution = attr
				res.Status = status
				res.Detail = "/play 302 → CDN：" + detail
				res.Raw = raw
				return res
			}
			if playResp.Status == http.StatusOK || playResp.Status == http.StatusPartialContent {
				if mediaContentType(playResp.ContentType) {
					res.Attribution = AttrOK
					res.Detail = fmt.Sprintf("/play 直出媒体 %d", playResp.Status)
					return res
				}
			}
			res.Attribution = AttrEntry
			res.Detail = fmt.Sprintf("入口 /play 换链失败 status=%d", playResp.Status)
			return res
		}
		if strings.HasPrefix(u.Path, "/emby") || strings.Contains(u.Path, "/emby/") {
			res.Attribution = AttrEmby
			res.Detail = "入口重定向到 Emby 内部路径（直链拦截未生效）"
			return res
		}
		// 直接 302 → CDN（回写直链模式或换链结果直出）。
		attr, status, detail, raw := s.probeCDN(ctx, loc, ua)
		res.Attribution = attr
		res.Status = status
		res.Detail = "入口 302 → CDN：" + detail
		res.Raw = raw
		return res
	}

	// 2) 入口直接返回（未拦截，Emby 自己处理）。
	switch {
	case resp.Status == http.StatusOK || resp.Status == http.StatusPartialContent:
		ct := strings.ToLower(resp.ContentType)
		switch {
		case strings.Contains(ct, "mpegurl"):
			res.Attribution = AttrTranscode
			res.Detail = "Emby 返回 HLS 播放列表（转码被触发，检查 Emby 转码/播放设置）"
		case mediaContentType(resp.ContentType):
			res.Attribution = AttrOK
			res.Detail = fmt.Sprintf("入口直出媒体 %d", resp.Status)
		default:
			res.Attribution = AttrEmby
			res.Detail = fmt.Sprintf("Emby 返回非媒体内容（status=%d content-type=%s）", resp.Status, resp.ContentType)
		}
	case resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden || resp.Status == http.StatusNotFound:
		res.Attribution = AttrEmby
		res.Detail = fmt.Sprintf("Emby 侧拒绝/未找到（status=%d）", resp.Status)
	case resp.Status == http.StatusBadGateway && strings.Contains(resp.BodyPrefix, "中枢不可用"):
		res.Attribution = AttrEntry
		res.Detail = "入口网关未拦截播放请求，回退到已停的中枢（502）"
	case resp.Status >= 500:
		res.Attribution = AttrEmby
		res.Detail = fmt.Sprintf("Emby 侧错误（status=%d）", resp.Status)
	default:
		res.Attribution = AttrUnknown
		res.Detail = fmt.Sprintf("未归类响应（status=%d content-type=%s）", resp.Status, resp.ContentType)
	}
	return res
}

// probeCDN 对 CDN 地址做只读 Range 探测（跟随重定向），分类归因。
func (s *Service) probeCDN(ctx context.Context, cdnURL, ua string) (attr string, status int, detail, raw string) {
	var lr probe.LinkResult
	err := s.cfg.Limiter.Do(ctx, func() error {
		lr = s.cfg.ProbeURL(ctx, cdnURL, ua)
		if lr.Err != "" {
			return errors.New("probe failed")
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return AttrUnknown, lr.Status, "上下文取消", ""
	}
	status = lr.Status
	attr = classifyLinkResult(lr)
	return attr, status, detailOf(lr), rawOf(lr)
}

// entryGet 经入口发一次不跟随重定向的 GET（Range bytes=0-1023），带限速。
func (s *Service) entryGet(ctx context.Context, rawURL, ua string) (EntryResponse, bool) {
	var resp EntryResponse
	err := s.cfg.Limiter.Do(ctx, func() error {
		resp = s.cfg.DoEntry(ctx, rawURL, ua)
		if resp.Err != "" {
			return errors.New("entry failed")
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return EntryResponse{Err: "context canceled"}, false
	}
	return resp, true
}

// embyItems 经统一入口查询 Emby 条目清单（Items?Fields=Path）。
func (s *Service) embyItems(ctx context.Context) ([]EmbyItem, error) {
	if s.cfg.ListEmbyItems != nil {
		var out []EmbyItem
		err := s.cfg.Limiter.Do(ctx, func() error {
			var e error
			out, e = s.cfg.ListEmbyItems(ctx)
			return e
		})
		return out, err
	}
	key := strings.TrimSpace(s.cfg.EmbyAPIKey)
	if key == "" {
		return nil, errors.New("playbackdrill: 缺少 emby.api_key，无法经入口查询 Emby 条目")
	}
	u := s.embyBase() + "/Items?api_key=" + url.QueryEscape(key) +
		"&Fields=Path&Recursive=true&IncludeItemTypes=Movie,Episode"
	var items []EmbyItem
	var reason string
	err := s.cfg.Limiter.Do(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			reason = "请求构造失败"
			return err
		}
		client := &http.Client{Timeout: 20 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			// 错误原文可能带 api_key 查询串，绝不外传（BR-R5）。
			reason = "入口不可达"
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			reason = fmt.Sprintf("status=%d", resp.StatusCode)
			return fmt.Errorf("emby items status %d", resp.StatusCode)
		}
		var body struct {
			Items []struct {
				ID   string `json:"Id"`
				Path string `json:"Path"`
			} `json:"Items"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
			reason = "响应解析失败"
			return err
		}
		for _, it := range body.Items {
			if it.ID == "" {
				continue
			}
			items = append(items, EmbyItem{ID: it.ID, Path: it.Path})
		}
		return nil
	})
	if err != nil {
		if reason == "" {
			reason = "请求失败"
		}
		return nil, fmt.Errorf("playbackdrill: 经入口查询 Emby 条目失败：%s", reason)
	}
	return items, nil
}

// strmRelFromEmbyPath 把 Emby 条目路径映射成中枢的 strm 相对路径（与入口层同口径）。
func (s *Service) strmRelFromEmbyPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || !strings.HasSuffix(strings.ToLower(p), ".strm") {
		return "", false
	}
	mount := strings.TrimRight(strings.TrimSpace(s.cfg.EmbyMediaMount), "/")
	if mount == "" {
		mount = "/media"
	}
	prefix := mount + "/"
	if !strings.HasPrefix(p, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(p, prefix)
	if rel == "" {
		return "", false
	}
	return rel, true
}

func (s *Service) embyBase() string {
	return strings.TrimRight(strings.TrimSpace(s.cfg.EntryBaseURL), "/") + "/emby"
}

// persistEvidence 把证据报告落成 BR-11 report 一条记录（raw/derived 归档）；同 id 幂等跳过。
func (s *Service) persistEvidence(ctx context.Context, rep EvidenceReport, kind string, extra map[string]any) (bool, error) {
	round := report.Round{
		ID:        rep.ReportID,
		StartedAt: rep.StartedAt,
		ElapsedMS: rep.ElapsedMS,
		OK:        rep.Ratio.Passed,
	}
	for _, it := range rep.Items {
		result := "ok"
		if it.Attribution != AttrOK {
			result = "failed"
		}
		round.Items = append(round.Items, report.Item{
			Target:    it.Target,
			Kind:      kind,
			Result:    result,
			ElapsedMS: it.ElapsedMS,
			Detail:    it.Attribution + " " + it.Detail,
			Raw:       it.Raw,
		})
	}
	summary := map[string]any{
		"mode":           rep.Mode,
		"ratio":          rep.Ratio,
		"attribution":    rep.Ratio.Counts,
		"threshold":      rep.Ratio.Threshold,
		"failed_samples": failedSamples(rep.Items, 10),
	}
	for k, v := range extra {
		summary[k] = v
	}
	round.Summary = summary

	if s.st != nil && round.ID != "" {
		exists, err := s.st.ReportExists(ctx, round.ID)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	if s.rep == nil {
		return false, nil
	}
	if err := s.rep.AppendRound(ctx, round); err != nil {
		return false, err
	}
	return false, nil
}

// failedSamples 取前 n 条失败样本（不含直链，只含归因与脱敏说明）。
func failedSamples(items []ItemResult, n int) []map[string]any {
	out := []map[string]any{}
	for _, it := range items {
		if it.Attribution == AttrOK {
			continue
		}
		out = append(out, map[string]any{
			"target":      it.Target,
			"attribution": it.Attribution,
			"detail":      it.Detail,
		})
		if len(out) >= n {
			break
		}
	}
	return out
}

func (s *Service) threshold(opt float64) float64 {
	if opt > 0 {
		return opt
	}
	if s.cfg.Threshold > 0 {
		return s.cfg.Threshold
	}
	return DefaultThreshold
}

// initCounts 初始化固定分类集合（零值也出现在报告里，便于阅读与比对）。
func initCounts(keys ...string) map[string]int {
	m := make(map[string]int, len(keys))
	for _, k := range keys {
		m[k] = 0
	}
	return m
}

func targetOf(row store.IndexedLinkRow) string {
	if strings.TrimSpace(row.Pickcode) != "" {
		return "link/" + row.Pickcode
	}
	return fmt.Sprintf("item/%d", row.MediaItemID)
}

// classifyLinkResult 把探测结果映射为归因分类（基线/ CDN 共用）：
// 可拉流 → ok；网络/超时 → unknown；401/403 → link_invalid；404/410 → resource_deleted；其他 → unknown。
func classifyLinkResult(lr probe.LinkResult) string {
	if lr.Playable() {
		return AttrOK
	}
	if lr.Err != "" {
		return AttrUnknown
	}
	switch strm.ClassifyFailure(lr.Status, lr.BodyPrefix) {
	case strm.FailureLinkInvalid:
		return AttrLinkInvalid
	case strm.FailureResourceDeleted:
		return AttrResourceDeleted
	default:
		return AttrUnknown
	}
}

// detailOf 生成不含直链原文的中文说明（只用状态码 / 内容类型 / Range 结果）。
func detailOf(lr probe.LinkResult) string {
	if lr.Err != "" {
		return "探测失败（网络/超时）"
	}
	ct := lr.ContentType
	if ct == "" {
		ct = "-"
	}
	rangeNote := "no-range"
	if lr.RangeOK() {
		rangeNote = "range=206"
	}
	switch classifyLinkResult(lr) {
	case AttrOK:
		return fmt.Sprintf("可拉流 status=%d ct=%s %s", lr.Status, ct, rangeNote)
	case AttrLinkInvalid:
		return fmt.Sprintf("直链失效 status=%d ct=%s", lr.Status, ct)
	case AttrResourceDeleted:
		return fmt.Sprintf("资源删除 status=%d ct=%s", lr.Status, ct)
	default:
		return fmt.Sprintf("未归类 status=%d ct=%s", lr.Status, ct)
	}
}

// rawOf 生成脱敏原始摘要（不含 URL / LocationRaw / BodyPrefix）。
func rawOf(lr probe.LinkResult) string {
	b, _ := json.Marshal(map[string]any{
		"status":        lr.Status,
		"content_type":  lr.ContentType,
		"content_range": lr.ContentRange,
		"accept_ranges": lr.AcceptRanges,
		"range_ok":      lr.RangeOK(),
		"location":      lr.LocationMasked,
	})
	return string(b)
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// resolveLocation 把 Location 解析成绝对地址；空/非法返回空串。
func resolveLocation(baseURL, loc string) string {
	loc = strings.TrimSpace(loc)
	if loc == "" {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(loc)
	if err != nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

// mediaContentType 判断响应内容类型是否媒体内容（不是网页/JSON/HLS 播放列表）。
func mediaContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "" {
		return false
	}
	if strings.Contains(ct, "html") || strings.Contains(ct, "json") || strings.Contains(ct, "mpegurl") || strings.Contains(ct, "text/") {
		return false
	}
	return strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") ||
		ct == "application/octet-stream" || ct == "application/x-matroska" || ct == "application/mp4"
}

func defaultProbeURL(ctx context.Context, rawURL, ua string) probe.LinkResult {
	opts := probe.DefaultOptions()
	opts.UA = ua
	opts.NoFollow = false // 跟随整条链：/play 换链 → 115 CDN
	opts.Timeout = 20 * time.Second
	return probe.ProbeURL(ctx, rawURL, opts)
}

func defaultDoEntry(ctx context.Context, rawURL, ua string) EntryResponse {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return EntryResponse{Err: "请求构造失败"}
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	req.Header.Set("Range", "bytes=0-1023")
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return EntryResponse{Err: "入口请求失败"}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return EntryResponse{
		Status:      resp.StatusCode,
		Location:    resp.Header.Get("Location"),
		ContentType: resp.Header.Get("Content-Type"),
		BodyPrefix:  string(body),
	}
}
