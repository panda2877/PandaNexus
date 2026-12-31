package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// 落地方式（BR-1 需求细化 §1.2 / §5）。
const (
	LandingTransfer = "transfer" // 网盘转存 / 跨盘复制
	LandingOffline  = "offline"  // 115 云离线（磁力 / 种子）
	LandingDisplay  = "display"  // 仅展示（百度 / 其他网盘）
)

// ParsedLink 是手动粘贴链接的解析结果（BR-1.3，需求细化 §5）。
type ParsedLink struct {
	Raw         string `json:"raw"`
	URL         string `json:"url"`
	PanType     string `json:"pan_type"` // 115 | quark | baidu | other | magnet | torrent
	ExtractCode string `json:"extract_code,omitempty"`
	InfoHash    string `json:"infohash,omitempty"`
	Landing     string `json:"landing"` // transfer | offline | display
	DisplayOnly bool   `json:"display_only"`
	Note        string `json:"note,omitempty"`
}

// ParsePastedLink 解析手动粘贴的链接 / 分享文本（含提取码、磁力、种子）。
// 无法识别时返回包裹 ErrUnsupportedLink 的错误，并说明支持的形态。
func ParsePastedLink(raw string) (ParsedLink, error) {
	original := strings.TrimSpace(raw)
	if original == "" {
		return ParsedLink{}, fmt.Errorf("%w: 文本为空。%s", ErrUnsupportedLink, supportedForms)
	}

	// 提取码：优先显式「提取码：xxxx」文案，其次 URL ?pwd=xxxx。
	extractCode := cleanExtractCode(original)

	magLoc := magnetInlineRe.FindStringIndex(original)
	urlLoc := urlInlineRe.FindStringIndex(original)
	useMagnet := magLoc != nil && (urlLoc == nil || magLoc[0] < urlLoc[0])

	if useMagnet {
		magnet := trimLinkPunct(original[magLoc[0]:magLoc[1]])
		infoHash, ok := extractInfohashFromMagnet(magnet)
		if !ok {
			return ParsedLink{}, fmt.Errorf("%w: 磁力链接缺少有效 infohash（需 urn:btih: 40 位 hex 或 32 位 base32）", ErrUnsupportedLink)
		}
		return ParsedLink{
			Raw:         original,
			URL:         normalizeMagnetInfohash(magnet),
			PanType:     "magnet",
			ExtractCode: extractCode,
			InfoHash:    infoHash,
			Landing:     LandingOffline,
		}, nil
	}

	if urlLoc == nil {
		return ParsedLink{}, fmt.Errorf("%w: 无法识别该链接。%s", ErrUnsupportedLink, supportedForms)
	}
	rawURL := trimLinkPunct(original[urlLoc[0]:urlLoc[1]])
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ParsedLink{}, fmt.Errorf("%w: 无法识别该链接。%s", ErrUnsupportedLink, supportedForms)
	}
	if extractCode == "" {
		extractCode = extractCodeFromURL(u.String())
	}
	cls := detectURLClass(u)
	if !cls.Valid {
		return ParsedLink{}, fmt.Errorf("%w: 无法识别该链接。%s", ErrUnsupportedLink, supportedForms)
	}
	u.Fragment = ""
	normalized := strings.TrimRight(u.String(), "/")
	pl := ParsedLink{
		Raw:         original,
		URL:         normalized,
		PanType:     cls.PanType,
		ExtractCode: extractCode,
		Landing:     cls.Landing,
		DisplayOnly: cls.DisplayOnly,
		Note:        cls.Note,
	}
	if cls.PanType == "magnet" {
		pl.URL = normalizeMagnetInfohash(normalized)
	}
	if cls.PanType == "magnet" || cls.PanType == "torrent" {
		if ih, ok := extractInfohashFromMagnet(pl.URL); ok {
			pl.InfoHash = ih
		}
	}
	return pl, nil
}

// SourceSpec 是来源配置项（配置 → 适配器工厂，BR-1.2）。
type SourceSpec struct {
	Name     string
	Kind     string // dmhy | mikan | acgrip | nyaa | anibt | rss | tg-channel | site
	URL      string
	Priority int
	Tags     string
	Enabled  bool
	Options  map[string]string
}

// BuildSources 按来源配置构建适配器列表（未知 kind 跳过或忽略）。
func BuildSources(specs []SourceSpec, client *http.Client) []Source {
	return buildSources(specs, client)
}

// SetSourceEnabled 启停来源（落库 + 运行期生效；未知来源返回错误）。
func (a *Aggregator) SetSourceEnabled(ctx context.Context, name string, enabled bool) error {
	if a.st == nil {
		return errors.New("search: 无存储，无法启停来源")
	}
	a.mu.Lock()
	_, ok := a.fetchers[name]
	a.mu.Unlock()
	if !ok {
		// 允许对库中已登记但当前未注册适配器的来源启停（例如来源配置被移除但历史保留）。
		if _, err := a.st.GetSource(ctx, name); err != nil {
			return fmt.Errorf("search: 未知来源 %q", name)
		}
	}
	if err := a.st.SetSourceEnabled(ctx, name, enabled); err != nil {
		return err
	}
	a.mu.Lock()
	if a.enabled == nil {
		a.enabled = map[string]bool{}
	}
	a.enabled[name] = enabled
	a.mu.Unlock()
	return nil
}

// CheckSource 手动检查单个来源（立即探测一次并更新状态）。
func (a *Aggregator) CheckSource(ctx context.Context, name string) (SourceOutcome, error) {
	return a.checkSource(ctx, name, "")
}

// ProbeSource 后台探活单个来源（带探测关键词，动漫源沿用独立超时上限并记录调用结果）。
func (a *Aggregator) ProbeSource(ctx context.Context, name, keyword string) (SourceOutcome, error) {
	return a.checkSource(ctx, name, keyword)
}

func (a *Aggregator) checkSource(ctx context.Context, name, keyword string) (SourceOutcome, error) {
	start := a.cfg.Now()
	a.mu.Lock()
	s, ok := a.fetchers[name]
	sem := a.sem[name]
	a.mu.Unlock()
	if !ok || s == nil {
		return SourceOutcome{}, fmt.Errorf("search: 未知来源 %q", name)
	}
	timeout := a.cfg.PerSourceTimeout
	if IsAnimeSource(s.Meta()) && a.cfg.AnimeSourceTimeout > 0 && a.cfg.AnimeSourceTimeout < timeout {
		timeout = a.cfg.AnimeSourceTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-probeCtx.Done():
		return SourceOutcome{}, fmt.Errorf("search: 检查来源 %s: %w", name, probeCtx.Err())
	}

	items, err := s.Fetch(probeCtx, keyword)
	if err == nil && probeCtx.Err() != nil {
		err = probeCtx.Err()
	}
	elapsed := a.cfg.Now().Sub(start).Milliseconds()
	out := SourceOutcome{Source: name, ElapsedMS: elapsed, Items: []Item{}}
	errText := ""
	if err != nil {
		errText = err.Error()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			if !strings.Contains(errText, "超时") {
				errText = "单源超时: " + errText
			}
			out.Status = "timeout"
		} else {
			out.Status = "failed"
		}
		out.Err = errText
	} else {
		normalized, invalid := NormalizeWithStats(name, items)
		out.Status = "ok"
		out.Items = normalized
		out.InvalidCount = invalid
	}
	if out.Items == nil {
		out.Items = []Item{}
	}

	a.recordCall(ctx, name, err == nil, len(out.Items), errText)
	a.fillSourceHealth(ctx, &out)
	a.fillEmptyStreak(name, &out)
	return out, nil
}
