package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// PlayTarget 是 302 换链端点的解析结果（BR-5 方案 1+2）。
type PlayTarget struct {
	MediaItemID int64
	URL         string    // 该 302 到的目标地址（115 直链，按当次请求 UA 签发）
	ExpireAt    time.Time // 直链失效时间（零值 = 未知）
	Mode        string    // 本次结束后 .strm 的模式：redirect | direct
	Writeback   bool      // 本次是否把直链回写进了 .strm
}

// playEndpoint 拼出 302 换链地址。
func (s *Service) playEndpoint(pc string) string {
	return strings.TrimRight(s.cfg.PlayBaseURL, "/") + "/" + url.PathEscape(pc)
}

// linkKey 取链用的文件标识：优先 pickcode（实测 115 downurl 需要 pickcode）。
func (s *Service) linkKey(m store.MediaItem) string {
	if m.P115Pickcode != "" {
		return m.P115Pickcode
	}
	return m.P115FileID
}

// fetch 按播放器 UA 取链；ua 为空时用适配器默认 UA。
func (s *Service) fetch(ctx context.Context, m store.MediaItem, ua string) (string, time.Time, error) {
	key := s.linkKey(m)
	if ua != "" {
		if up, ok := s.provider.(linkprovider.UAProvider); ok {
			return up.FetchWithUA(ctx, key, ua)
		}
	}
	return s.provider.Fetch(ctx, key)
}

// expired 判断 strm_link.expires_at 是否已过期（空/不可解析 → false，不当作过期）。
func (s *Service) expired(expiresAt string, now time.Time) bool {
	if strings.TrimSpace(expiresAt) == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return false
	}
	return !now.Before(t)
}

// ResolveRedirect 处理 302 换链端点的请求（BR-5 方案 1+2）：
//
//  1. 已回写直链（mode=direct）且 UA 一致、未过期 → 直接 302 到已有直链（不再调 115）；
//  2. 否则按当次请求的 UA 调 115 取链（UA 绑定，M-6）；
//  3. UA 学习：同一 UA 连续命中 ≥2 次且从未见过其它 UA → 把直链回写进 .strm（mode=direct）,
//     下次播放不经中枢；一旦见到第二个 UA → multi_ua=1，永不再回写，.strm 固定为 302 换链地址。
//
// 任何情况下 .strm 都指向「当次 UA 能播的地址」；失败不写坏 .strm。
func (s *Service) ResolveRedirect(ctx context.Context, pickcode, ua string) (PlayTarget, error) {
	if strings.TrimSpace(pickcode) == "" {
		return PlayTarget{}, errors.New("library: pickcode 为空")
	}
	m, err := s.st.GetMediaItemByPickcode(ctx, pickcode)
	if err != nil {
		return PlayTarget{}, err
	}
	now := s.now()
	l, lerr := s.st.GetStrmLink(ctx, m.ID)
	hasLink := lerr == nil
	if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
		return PlayTarget{MediaItemID: m.ID}, lerr
	}

	// 1) 命中已回写直链：同 UA 且未过期 → 不再调 115。
	if !s.cfg.DisableWriteback && hasLink && l.Mode == ModeDirect && l.PlayerUA == ua && l.URL != "" && !s.expired(l.ExpiresAt, now) {
		return PlayTarget{
			MediaItemID: m.ID, URL: l.URL, ExpireAt: parseExpire(l.ExpiresAt),
			Mode: ModeDirect, Writeback: true,
		}, nil
	}

	// 2) UA 观测（学习/多 UA 判定）。
	hits, multiUA, lastUA := 0, false, ""
	if hasLink {
		hits, multiUA, lastUA = l.PlayerUAHits, l.MultiUA, l.PlayerUA
	}
	switch {
	case lastUA == "" || lastUA == ua:
		hits++
	default:
		// 见到第二个播放器 UA：永久关闭回写（.strm 只能是 302 换链地址）。
		multiUA = true
		hits = 1
	}

	// 3) 按当次请求的 UA 取链。
	u, exp, ferr := s.fetch(ctx, m, ua)
	if ferr != nil {
		if hasLink {
			_, _ = s.RecordFailure(ctx, m.ID, ferr)
		}
		return PlayTarget{MediaItemID: m.ID, Mode: ModeRedirect}, ferr
	}

	// 4) 决定 .strm 写什么：回写直链（学习成功）或 302 换链地址。
	writeback := !s.cfg.DisableWriteback && !multiUA && hits >= 2 && m.StrmRelPath != ""
	mode := ModeRedirect
	target := s.playEndpoint(pickcode)
	expiresAt := ""
	if writeback {
		mode = ModeDirect
		target = u
		expiresAt = formatExpire(exp)
	}
	if m.StrmRelPath != "" {
		if _, werr := strm.WriteAtomic(s.cfg.Root, m.StrmRelPath, target); werr != nil {
			// 写 .strm 失败不得连累播放：降级为 302 换链模式（本次仍 302 到刚取到的直链）。
			writeback = false
			mode = ModeRedirect
			target = s.playEndpoint(pickcode)
			expiresAt = ""
		}
	}
	if _, uerr := s.st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: m.ID, FileID: m.P115FileID, Pickcode: pickcode,
		Mode: mode, PlayerUA: ua, PlayerUAHits: hits, MultiUA: multiUA,
		URL: target, URLHash: strm.URLHash(target),
		IssuedAt: now.Format(time.RFC3339), ExpiresAt: expiresAt, CheckResult: "ok",
	}); uerr != nil {
		return PlayTarget{MediaItemID: m.ID, Mode: mode}, uerr
	}
	return PlayTarget{
		MediaItemID: m.ID, URL: u, ExpireAt: exp, Mode: mode, Writeback: writeback,
	}, nil
}

// resetOutcome 是单条重置的结果（.strm 是否实际重写 / strm_link 是否变化）。
type resetOutcome struct {
	Written     bool
	LinkChanged bool
}

// resetItemToRedirect 把单条条目的 .strm 原子重写为 302 换链地址，并把 strm_link 复位回
// redirect 模式：清空 player_ua / player_ua_hits / expires_at / failure_kind / raw_error，
// url 改为换链地址；multi_ua 标记按既有语义保留（防回写）。不调 115。
func (s *Service) resetItemToRedirect(ctx context.Context, m store.MediaItem, l store.Link, hasLink bool) (resetOutcome, error) {
	return s.resetItemToRedirectBase(ctx, m, l, hasLink, "")
}

// NormalizePlayBaseURL 规范化用户填写的入口前缀：接受带或不带 /play 后缀的 http(s) 根地址，输出 <origin>/play 形态。
func NormalizePlayBaseURL(raw string) (string, error) {
	t := strings.TrimRight(strings.TrimSpace(raw), "/")
	if t == "" {
		return "", nil
	}
	u, err := url.Parse(t)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("入口基地址无效：须为 http(s)://主机:端口 或 .../play")
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		p = "/play"
	} else if !strings.HasSuffix(p, "/play") {
		p += "/play"
	}
	return u.Scheme + "://" + u.Host + p, nil
}

func (s *Service) resetItemToRedirectBase(ctx context.Context, m store.MediaItem, l store.Link, hasLink bool, baseOverride string) (resetOutcome, error) {
	var out resetOutcome
	if m.P115Pickcode == "" {
		return out, fmt.Errorf("library: 条目 %d 缺少 pickcode，无法复位为 302 换链地址", m.ID)
	}
	base := strings.TrimRight(strings.TrimSpace(baseOverride), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(s.cfg.PlayBaseURL), "/")
	}
	if base == "" {
		return out, errors.New("library: 未配置 PlayBaseURL，无法复位为 302 换链地址")
	}
	target := base + "/" + url.PathEscape(m.P115Pickcode)
	if m.StrmRelPath != "" {
		changed, err := strm.WriteAtomic(s.cfg.Root, m.StrmRelPath, target)
		if err != nil {
			return out, err
		}
		out.Written = changed
	}
	multi := hasLink && l.MultiUA
	changed, err := s.st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: m.ID, FileID: m.P115FileID, Pickcode: m.P115Pickcode,
		Mode: ModeRedirect, PlayerUA: "", PlayerUAHits: 0, MultiUA: multi,
		URL: target, URLHash: strm.URLHash(target),
		IssuedAt: s.now().Format(time.RFC3339), CheckResult: "ok",
	})
	if err != nil {
		return out, err
	}
	out.LinkChanged = changed
	return out, nil
}

// ResetToRedirect 把条目 .strm 复位为 302 换链地址（清掉 UA 学习状态；multi_ua 标记保留）。
// 用于：多设备/换播放器导致回写直链后别人 403 时的人工自救。
func (s *Service) ResetToRedirect(ctx context.Context, itemID int64) error {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return err
	}
	l, lerr := s.st.GetStrmLink(ctx, itemID)
	if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
		return lerr
	}
	_, err = s.resetItemToRedirect(ctx, m, l, lerr == nil)
	return err
}

func parseExpire(s string) time.Time {
	if strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// RegenerateItemRedirect 把单条条目的 .strm 重新生成为 302 换链地址（customBase 为空用默认 PlayBaseURL）。
// 不调 115、不删文件，幂等。
func (s *Service) RegenerateItemRedirect(ctx context.Context, itemID int64, customBase string) (ResetDirectItem, error) {
	if strings.TrimSpace(customBase) != "" {
		nb, nerr := NormalizePlayBaseURL(customBase)
		if nerr != nil {
			return ResetDirectItem{}, nerr
		}
		customBase = nb
	}
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return ResetDirectItem{}, err
	}
	l, lerr := s.st.GetStrmLink(ctx, itemID)
	if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
		return ResetDirectItem{}, lerr
	}
	out, err := s.resetItemToRedirectBase(ctx, m, l, lerr == nil, customBase)
	if err != nil {
		return ResetDirectItem{}, err
	}
	return ResetDirectItem{MediaItemID: m.ID, Pickcode: m.P115Pickcode, Written: out.Written, LinkChanged: out.LinkChanged}, nil
}
