package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"pandanexus/internal/store"
)

// ResetDirectItem 是批量重置中单条的结果。
type ResetDirectItem struct {
	MediaItemID int64
	Pickcode    string
	Written     bool // .strm 是否实际重写（false = 内容已是换链地址，幂等未重写）
	LinkChanged bool // strm_link.url_hash 是否变化
}

// ResetDirectResult 是 ResetDirectToRedirect 的汇总。
type ResetDirectResult struct {
	Candidates int // 命中的 mode=direct 条目数
	Reset      int // 成功重置为 redirect 的条目数
	Written    int // .strm 实际重写条数
	Unchanged  int // .strm 内容已相同、未重写的条数
	Failed     int // 重置失败条数
	Items      []ResetDirectItem
	Failures   []string
}

// ResetDirectToRedirect 把 mode=direct 的条目批量重置回 redirect（BR-5 待办 #8）。
//
//   - pickcode 非空：只处理该 pickcode 的条目（不存在返回 sql.ErrNoRows；非 direct 无操作）；
//   - pickcode 为空：处理全部 mode=direct 条目；
//   - 每条：.strm 原子重写为 <PlayBaseURL>/<pickcode>（内容相同则 WriteAtomic 跳过，幂等），
//     strm_link 置回 mode=redirect 并重置 direct 相关字段；不调 115，不删 .strm；
//   - 重复执行时已无 direct 条目 → Candidates=0，无任何写入。
//   - 单条失败计入 Failed 并继续；只有库错误 / ctx 取消 / 未配 PlayBaseURL 才返回 error。
func (s *Service) ResetDirectToRedirect(ctx context.Context, pickcode string) (ResetDirectResult, error) {
	var res ResetDirectResult
	if s.cfg.PlayBaseURL == "" {
		return res, errors.New("library: 未配置 PlayBaseURL，无法复位为 302 换链地址")
	}
	pickcode = strings.TrimSpace(pickcode)

	var links []store.Link
	if pickcode != "" {
		m, err := s.st.GetMediaItemByPickcode(ctx, pickcode)
		if err != nil {
			return res, err
		}
		l, lerr := s.st.GetStrmLink(ctx, m.ID)
		if errors.Is(lerr, sql.ErrNoRows) {
			return res, nil
		}
		if lerr != nil {
			return res, lerr
		}
		if l.Mode != ModeDirect {
			return res, nil
		}
		links = []store.Link{l}
	} else {
		var err error
		links, err = s.st.ListStrmLinksByMode(ctx, ModeDirect)
		if err != nil {
			return res, err
		}
	}
	res.Candidates = len(links)

	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		m, err := s.st.GetMediaItem(ctx, l.MediaItemID)
		if err != nil {
			res.Failed++
			res.Failures = append(res.Failures, fmt.Sprintf("item=%d: %v", l.MediaItemID, err))
			continue
		}
		out, rerr := s.resetItemToRedirect(ctx, m, l, true)
		if rerr != nil {
			res.Failed++
			res.Failures = append(res.Failures, fmt.Sprintf("item=%d pickcode=%s: %v", m.ID, m.P115Pickcode, rerr))
			continue
		}
		res.Reset++
		if out.Written {
			res.Written++
		} else {
			res.Unchanged++
		}
		res.Items = append(res.Items, ResetDirectItem{
			MediaItemID: m.ID, Pickcode: m.P115Pickcode,
			Written: out.Written, LinkChanged: out.LinkChanged,
		})
	}
	return res, nil
}
