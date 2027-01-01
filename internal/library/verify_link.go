package library

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/probe"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// VerifyLinkResult 是「302 网盘换链 + 直链可播」双重校验的单条结果（不含直链原文）。
type VerifyLinkResult struct {
	ItemID      int64  `json:"item_id"`
	Title       string `json:"title"`
	FetchOK     bool   `json:"fetch_ok"`     // 向 115 换链 API 取直链成功
	Playable    bool   `json:"playable"`     // 直链拉流探测为媒体内容（200/206 且非网页）
	CheckResult string `json:"check_result"` // 写入 strm_link.check_result 的值（ok / link_invalid / resource_deleted / unknown）
	FailureKind string `json:"failure_kind,omitempty"`
	State       string `json:"state"`
	Detail      string `json:"detail"` // 已脱敏的结论文字
}

// VerifyLink 做完整的换链校验（不修改 .strm 内容，纯校验 + 状态标记）：
//  1. 用 pickcode 按 ua 真实调 115 换链接口验证网盘侧能否出链；失败则按 linkprovider 分类记失败，
//     link_invalid / resource_deleted 触发显式状态迁移（已入库 → 降级 / 失效），unknown 只记录不降级。
//  2. 取链成功后用拉流探针（跟随 302、Range bytes=0-1023、非网页 Content-Type）验证新直链可播。
//     可播则清检测失败标记；若原为降级(link_invalid) 且符合恢复条件则自动退回「已入库」。
func (s *Service) VerifyLink(ctx context.Context, itemID int64, ua string, customProbe ...func(context.Context, string, probe.Options) probe.LinkResult) (VerifyLinkResult, error) {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return VerifyLinkResult{}, err
	}
	out := VerifyLinkResult{ItemID: itemID, Title: m.Title, State: m.State}
	// 115 直链按取链时的 UA 绑定鉴权：若 DefaultUA 未配置，底层取链走 netdisk.DefaultUA，
	// 探针也必须用同一个非空 UA，否则会带 Go-http-client 默认 UA 触发 CDN 403 误判 link_invalid。
	if ua == "" {
		ua = s.cfg.DefaultUA
	}
	if ua == "" {
		ua = netdisk.DefaultUA
	}

	u, _, ferr := s.fetch(ctx, m, ua)
	if ferr != nil {
		kind, recErr := s.RecordFailure(ctx, itemID, ferr)
		if recErr != nil {
			return out, recErr
		}
		out.FailureKind = kind
		out.CheckResult = kind
		switch kind {
		case strm.FailureLinkInvalid:
			out.Detail = "115 网盘换链被拒（link_invalid，直链失效类错误）"
			if m.State == StateIndexed {
				if derr := s.Degrade(ctx, itemID, kind); derr == nil {
					out.State = StateDegraded
				}
			}
		case strm.FailureResourceDeleted:
			out.Detail = "115 侧资源已删除（resource_deleted，终态）"
			if m.State == StateIndexed {
				if derr := s.Degrade(ctx, itemID, kind); derr == nil {
					out.State = StateInvalid
				}
			}
		default:
			out.Detail = "115 换链未成功：网络/超时或接口暂不可用（unknown，不按失效降级）"
			out.CheckResult = strm.FailureUnknown
			out.FailureKind = strm.FailureUnknown
		}
		return out, nil
	}
	out.FetchOK = true

	opts := probe.DefaultOptions()
	opts.NoFollow = false
	opts.UA = ua
	opts.Range = "bytes=0-1023"
	opts.Timeout = 15 * time.Second
	fn := probe.ProbeURL
	if len(customProbe) > 0 && customProbe[0] != nil {
		fn = customProbe[0]
	}
	lr := fn(ctx, u, opts)
	if lr.Playable() {
		if err := s.st.UpdateStrmLinkCheck(ctx, itemID, "ok", "", ""); err != nil && errors.Is(err, sql.ErrNoRows) {
			// 无 link 行则补建（保持 302 换链地址）
			target := u
			mode := ModeDirect
			if s.cfg.PlayBaseURL != "" && m.P115Pickcode != "" {
				target = s.playEndpoint(m.P115Pickcode)
				mode = ModeRedirect
			}
			_, _ = s.st.UpsertStrmLink(ctx, store.Link{
				MediaItemID: m.ID, FileID: m.P115FileID, Pickcode: m.P115Pickcode,
				Mode: mode, URL: target, URLHash: strm.URLHash(target), CheckResult: "ok",
			})
		}
		out.Playable = true
		out.CheckResult = "ok"
		out.Detail = lr.Verdict()
		if m.State == StateDegraded {
			if l, lerr := s.st.GetStrmLink(ctx, m.ID); lerr == nil || errors.Is(lerr, sql.ErrNoRows) {
				if recovered, rerr := s.recoverIfDegraded(ctx, m, l); rerr == nil && recovered {
					out.State = StateIndexed
				}
			}
		}
		return out, nil
	}

	fk := lr.FailureKind
	if fk == "" {
		fk = strm.FailureUnknown
	}
	verdict := lr.Verdict()
	_ = s.st.UpdateStrmLinkCheck(ctx, itemID, fk, fk, verdict)
	out.FailureKind = fk
	out.CheckResult = fk
	out.Detail = verdict
	if (fk == strm.FailureLinkInvalid || fk == strm.FailureResourceDeleted) && m.State == StateIndexed {
		if derr := s.Degrade(ctx, itemID, fk); derr == nil {
			m2, _ := s.st.GetMediaItem(ctx, m.ID)
			if m2.ID != 0 {
				out.State = m2.State
			}
		}
	}
	return out, nil
}
