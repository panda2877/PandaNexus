package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

// Config 是 library.Service 的配置。
// 续期分支配置项为 RenewPolicy（值 expire|on_invalid），CLI 对应 --renew-policy。
type Config struct {
	Root        string           // 媒体库根目录：.strm 落盘根（演示/测试用临时目录）
	RenewPolicy RenewPolicy      // 续期分支：expire | on_invalid（空 = expire）
	RenewSkew   time.Duration    // 到期前多久开始续期（空 = 10m）
	Now         func() time.Time // 时钟注入（测试/演示用），nil = time.Now

	// PlayBaseURL 是 302 换链端点的对外前缀（如 http://host:port/play）。
	// 非空且条目有 pickcode 时，入库写的 .strm 内容是 <PlayBaseURL>/<pickcode>（redirect 模式）；
	// 空则退化为旧行为：直接写入取链直链。
	PlayBaseURL string
	// DefaultUA 是入库/兑期时的默认取链 UA（空则用适配器默认值）。
	DefaultUA string
	// DisableWriteback = true 时永不回写直链（.strm 恒为 302 换链地址）。
	DisableWriteback bool
}

// Service 是入库与续期主干的领域服务。
type Service struct {
	st       *store.Store
	provider linkprovider.Provider
	cfg      Config
}

// NewService 构造服务；provider 为取链适配器（P2 用 linkprovider.FakeProvider）。
func NewService(st *store.Store, p linkprovider.Provider, cfg Config) (*Service, error) {
	if st == nil {
		return nil, errors.New("library: store 不能为空")
	}
	if p == nil {
		return nil, errors.New("library: provider 不能为空")
	}
	if cfg.RenewPolicy == "" {
		cfg.RenewPolicy = RenewExpire
	}
	if _, err := ParseRenewPolicy(string(cfg.RenewPolicy)); err != nil {
		return nil, err
	}
	if cfg.RenewSkew <= 0 {
		cfg.RenewSkew = DefaultRenewSkew
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{st: st, provider: p, cfg: cfg}, nil
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// RenewPolicy 返回当前续期策略（巡检调度用）。
func (s *Service) RenewPolicy() RenewPolicy { return s.cfg.RenewPolicy }

// RenewSkew 返回到期前提前续期的时长（巡检调度用）。
func (s *Service) RenewSkew() time.Duration { return s.cfg.RenewSkew }

// IndexResult 是 Index 的返回。
type IndexResult struct {
	TaskID      int64
	IdemKey     string
	TaskCreated bool
	Written     bool // .strm 是否发生写入（false = 幂等跳过）
	URLChanged  bool // strm_link url_hash 是否变化
	URLHash     string
	ExpireAt    time.Time
	State       string
}

// RenewResult 是 Renew / Refresh 的返回。
type RenewResult struct {
	Action      string
	Written     bool
	URLChanged  bool
	URLHash     string
	ExpireAt    time.Time
	RenewedAt   string
	State       string
	FailureKind string
}

// Advance 推进条目状态：只允许单向推进（CanTransition），非法回退返回错误且不落库。
func (s *Service) Advance(ctx context.Context, itemID int64, to string) error {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return err
	}
	if err := CanTransition(m.State, to); err != nil {
		return err
	}
	fk := m.FailureKind
	switch to {
	case StateDegraded:
		fk = strm.FailureLinkInvalid
	case StateInvalid:
		fk = strm.FailureResourceDeleted
	}
	return s.st.UpdateMediaItemState(ctx, itemID, to, fk)
}

// Index 入库主干：取链 → 原子写 .strm（幂等）→ 记录 strm_link → 已刮削→已入库 → 幂等任务行 done。
// 降级(link_invalid)条目允许直接重新入库（按 CanRecover 恢复语义回到 已入库，清空 failure_kind、
// check_result=ok）；失效(resource_deleted)是终态直接拒绝；其他非法迁移同样拒绝且不产生副作用。
// 幂等键 <media_item_id>:<组织任务id>；重复触发只更新同一行。
// 取链/写盘失败只把任务置 failed 并记录失败种类，不推进条目状态、不写空/半截 .strm。
func (s *Service) Index(ctx context.Context, itemID, organizeTaskID int64) (IndexResult, error) {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return IndexResult{}, err
	}
	if m.StrmRelPath == "" {
		return IndexResult{}, fmt.Errorf("library: 条目 %d 缺少 strm_rel_path", itemID)
	}
	// 状态机前置校验：非法迁移（含 失效 终态）在写 .strm / 建任务前就拒绝，避免产生副作用。
	// 降级(link_invalid) 按恢复语义允许直接重新入库；失效(resource_deleted) 拒绝、不复活。
	failKind := m.FailureKind
	if m.State == StateDegraded && failKind == "" {
		if l, lerr := s.st.GetStrmLink(ctx, itemID); lerr == nil {
			failKind = l.FailureKind
		}
	}
	if err := CanIndex(m.State, failKind); err != nil {
		return IndexResult{}, err
	}
	start := s.now()
	idem := store.IndexTaskIdemKey(itemID, organizeTaskID)
	taskID, created, err := s.st.UpsertLibraryIndexTask(ctx, store.LibraryIndexTask{
		MediaItemID: itemID, OrganizeTaskID: organizeTaskID, IdemKey: idem, State: "running",
	})
	if err != nil {
		return IndexResult{}, err
	}
	res := IndexResult{TaskID: taskID, IdemKey: idem, TaskCreated: created}
	markFailed := func(cause error) (IndexResult, error) {
		kind := linkprovider.ClassifyError(cause)
		_, _, upsertErr := s.st.UpsertLibraryIndexTask(ctx, store.LibraryIndexTask{
			MediaItemID: itemID, OrganizeTaskID: organizeTaskID, IdemKey: idem, State: "failed",
			Error: cause.Error(), ElapsedMs: s.now().Sub(start).Milliseconds(),
		})
		if upsertErr != nil {
			return res, upsertErr
		}
		// 失败只记录种类，不改条目状态。
		if _, getErr := s.st.GetStrmLink(ctx, itemID); getErr == nil {
			_, _ = s.RecordFailure(ctx, itemID, cause)
		}
		_ = kind
		return res, cause
	}

	// 方案 1（BR-5 §1）：配了 302 换链端点且条目有 pickcode → .strm 写换链地址（无过期），
	// 直链由端点按播放器 UA 现场取；否则退化为旧行为（直接写取链直链）。
	var (
		u        string
		expireAt time.Time
		mode     = ModeDirect
	)
	if s.cfg.PlayBaseURL != "" && m.P115Pickcode != "" {
		u = s.playEndpoint(m.P115Pickcode)
		mode = ModeRedirect
	} else {
		u, expireAt, err = s.fetch(ctx, m, "")
		if err != nil {
			return markFailed(err)
		}
	}
	changed, err := strm.WriteAtomic(s.cfg.Root, m.StrmRelPath, u)
	if err != nil {
		return markFailed(err)
	}
	hash := strm.URLHash(u)
	linkChanged, err := s.st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: itemID, FileID: m.P115FileID, Pickcode: m.P115Pickcode,
		Mode: mode, URL: u, URLHash: hash,
		IssuedAt: s.now().Format(time.RFC3339), ExpiresAt: formatExpire(expireAt),
		CheckResult: "ok",
	})
	if err != nil {
		return markFailed(err)
	}
	if m.State != StateIndexed {
		if m.State == StateDegraded {
			// 降级(link_invalid) → 已入库：按恢复语义推进，清空 failure_kind（check_result=ok 已由 UpsertStrmLink 写入）。
			if err := CanRecover(m.State, StateIndexed, failKind); err != nil {
				return markFailed(err)
			}
			if err := s.st.UpdateMediaItemState(ctx, itemID, StateIndexed, ""); err != nil {
				return markFailed(err)
			}
		} else if err := s.Advance(ctx, itemID, StateIndexed); err != nil {
			return markFailed(err)
		}
	}
	if _, _, err := s.st.UpsertLibraryIndexTask(ctx, store.LibraryIndexTask{
		MediaItemID: itemID, OrganizeTaskID: organizeTaskID, IdemKey: idem, State: "done",
		ElapsedMs: s.now().Sub(start).Milliseconds(),
	}); err != nil {
		return res, err
	}
	res.Written = changed
	res.URLChanged = linkChanged
	res.URLHash = hash
	res.ExpireAt = expireAt
	res.State = StateIndexed
	return res, nil
}

// Renew 定时续期分支（对应「有 expire 的直链：定时续期 + 改写 .strm」）：
//   - 仅当配置 RenewPolicy=expire、strm_link.expires_at 非空且 now 到达 expires_at - RenewSkew 时才重取；
//   - 否则返回 ActionSkipped（无 expire 或策略为 on_invalid → 只在失效时重取，见 Refresh）；
//   - 重取成功后按 URL 是否变化改写 .strm（幂等）并更新 strm_link（变化时记 renewed_at）；
//   - 重取失败只记录失败种类（RecordFailure，不改条目状态）。
func (s *Service) Renew(ctx context.Context, itemID int64) (RenewResult, error) {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return RenewResult{}, err
	}
	l, err := s.st.GetStrmLink(ctx, itemID)
	if err != nil {
		return RenewResult{}, err
	}
	res := RenewResult{
		Action: ActionSkipped, URLHash: l.URLHash, RenewedAt: l.RenewedAt,
		State: m.State, FailureKind: l.FailureKind,
	}
	var expiresAt time.Time
	if l.ExpiresAt != "" {
		if t, parseErr := time.Parse(time.RFC3339, l.ExpiresAt); parseErr == nil {
			expiresAt = t
		}
	}
	if l.Mode == ModeRedirect {
		// .strm 是静态 302 换链地址（无过期）；直链由端点在播放时现取，不需要续期。
		return res, nil
	}
	if !RenewDue(s.cfg.RenewPolicy, expiresAt, s.now(), s.cfg.RenewSkew) {
		return res, nil
	}
	return s.refetch(ctx, m, l, res)
}

// Refresh 失效时重取分支（对应「无 expire 的直链：只在失效时重取」）并做失效判定：
//   - 取链成功 → 改写 .strm（幂等）/更新 strm_link（URL 变化记 renewed_at），清空失败标记；
//   - 取链失败 → 先用 RecordFailure 只记录失败种类（不改状态），再显式迁移：
//     link_invalid → 降级；resource_deleted → 失效；unknown → 保持原状态（下轮重试）；
//   - 任何情况都不自动删除 .strm 文件（BR-5 §4.3）。
func (s *Service) Refresh(ctx context.Context, itemID int64) (RenewResult, error) {
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return RenewResult{}, err
	}
	l, err := s.st.GetStrmLink(ctx, itemID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RenewResult{}, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		l = store.Link{MediaItemID: itemID, Pickcode: m.P115Pickcode, PlayerUA: s.cfg.DefaultUA, Mode: ModeDirect}
		if s.cfg.DisableWriteback || s.cfg.PlayBaseURL != "" {
			l.Mode = ModeRedirect
		}
	}
	res := RenewResult{
		URLHash: l.URLHash, RenewedAt: l.RenewedAt,
		State: m.State, FailureKind: m.FailureKind,
	}
	u, expireAt, ferr := s.fetch(ctx, m, l.PlayerUA)
	if ferr != nil {
		kind, recErr := s.RecordFailure(ctx, itemID, ferr)
		if recErr != nil {
			return res, recErr
		}
		res.FailureKind = kind
		if kind == strm.FailureUnknown {
			// unknown 不算失效：只记录种类，保持原状态。
			res.Action = ActionFailedUnknown
			return res, nil
		}
		if m.State == StateIndexed {
			// 显式状态迁移：已入库 → 降级/失效（.strm 保留不动）。
			if dErr := s.Degrade(ctx, itemID, kind); dErr != nil {
				return res, dErr
			}
			m2, gErr := s.st.GetMediaItem(ctx, itemID)
			if gErr != nil {
				return res, gErr
			}
			res.State = m2.State
		}
		if kind == strm.FailureLinkInvalid {
			res.Action = ActionDegraded
		} else {
			res.Action = ActionInvalidated
		}
		return res, nil
	}

	// 重取成功：复用与续期相同的写盘/落库路径。
	res, err = s.applyFetched(ctx, m, l, res, u, expireAt)
	return res, err
}

// refetch 是 Renew 命中后的重取路径；失败只记录失败种类（不改状态）。
func (s *Service) refetch(ctx context.Context, m store.MediaItem, l store.Link, res RenewResult) (RenewResult, error) {
	u, expireAt, err := s.fetch(ctx, m, l.PlayerUA)
	if err != nil {
		kind, recErr := s.RecordFailure(ctx, m.ID, err)
		if recErr != nil {
			return res, recErr
		}
		res.FailureKind = kind
		res.Action = ActionFailedUnknown
		return res, err
	}
	return s.applyFetched(ctx, m, l, res, u, expireAt)
}

// applyFetched 把新取到的直链落盘并更新 strm_link（幂等）。
func (s *Service) applyFetched(ctx context.Context, m store.MediaItem, l store.Link, res RenewResult, u string, expireAt time.Time) (RenewResult, error) {
	// redirect 模式或关闭回写时：换链只用于验证/续签可用性，.strm 与 strm_link.url 始终保持 302 换链地址，
	// 绝不把会过期的 115 直链写回 .strm 造成「DB 标 redirect、文件存直链」的不一致。
	target := u
	mode := l.Mode
	expiresStr := formatExpire(expireAt)
	if (s.cfg.DisableWriteback || l.Mode == ModeRedirect) && s.cfg.PlayBaseURL != "" && m.P115Pickcode != "" {
		target = s.playEndpoint(m.P115Pickcode)
		mode = ModeRedirect
		expiresStr = ""
	}
	changed, err := strm.WriteAtomic(s.cfg.Root, m.StrmRelPath, target)
	if err != nil {
		return res, err
	}
	hash := strm.URLHash(target)
	linkChanged, err := s.st.UpsertStrmLink(ctx, store.Link{
		MediaItemID: m.ID, FileID: m.P115FileID, Pickcode: l.Pickcode,
		Mode: mode, PlayerUA: l.PlayerUA, PlayerUAHits: l.PlayerUAHits, MultiUA: l.MultiUA,
		URL: target, URLHash: hash,
		IssuedAt: s.now().Format(time.RFC3339), ExpiresAt: expiresStr,
		CheckResult: "ok",
	})
	if err != nil {
		return res, err
	}
	// 读取最新 renewed_at（URL 变化时 store 写入 renewed_at）。
	l2, err := s.st.GetStrmLink(ctx, m.ID)
	if err != nil {
		return res, err
	}
	res.URLHash = hash
	res.ExpireAt = expireAt
	res.RenewedAt = l2.RenewedAt
	res.Written = changed
	res.URLChanged = linkChanged
	res.FailureKind = ""
	if linkChanged || changed {
		res.Action = ActionRewritten
	} else {
		res.Action = ActionUnchanged
	}
	// 降级条目续签成功 → 自动恢复到 已入库（BR-5 W-6）。
	recovered, err := s.recoverIfDegraded(ctx, m, l)
	if err != nil {
		return res, err
	}
	if recovered {
		res.State = StateIndexed
	}
	return res, nil
}

// recoverIfDegraded 把「降级(link_invalid)」条目在续签成功后恢复成 已入库（清空 failure_kind）。
// 失效（resource_deleted）是终态不动；unknown 不改状态；.strm 文件始终保留（BR-5 §4.3）。
// recovered 表示本次是否发生了恢复。
func (s *Service) recoverIfDegraded(ctx context.Context, m store.MediaItem, l store.Link) (bool, error) {
	if m.State != StateDegraded {
		return false, nil
	}
	kind := m.FailureKind
	if kind == "" {
		kind = l.FailureKind
	}
	if kind != strm.FailureLinkInvalid {
		return false, nil
	}
	if err := CanRecover(m.State, StateIndexed, kind); err != nil {
		return false, err
	}
	if err := s.st.UpdateMediaItemState(ctx, m.ID, StateIndexed, ""); err != nil {
		return false, err
	}
	return true, nil
}

// RecordFailure 只记录失败种类到 strm_link（check_result / failure_kind / raw_error），
// 不修改 media_item.state（状态迁移只能由 Advance / Degrade 显式发起）。
func (s *Service) RecordFailure(ctx context.Context, itemID int64, cause error) (string, error) {
	kind := linkprovider.ClassifyError(cause)
	raw := ""
	if cause != nil {
		raw = cause.Error()
	}
	if err := s.st.UpdateStrmLinkCheck(ctx, itemID, kind, kind, raw); err != nil {
		return kind, err
	}
	return kind, nil
}

// Degrade 显式状态迁移：已入库 → 降级(link_invalid) / 失效(resource_deleted)。
// unknown 不触发状态迁移（返回错误）；任何情况都不删除 .strm 文件。
func (s *Service) Degrade(ctx context.Context, itemID int64, failureKind string) error {
	to := StateForFailure(failureKind)
	if to == "" {
		return fmt.Errorf("library: 失效类型 %q 不触发状态迁移（unknown 仅记录，下轮重试）", failureKind)
	}
	m, err := s.st.GetMediaItem(ctx, itemID)
	if err != nil {
		return err
	}
	if err := CanTransition(m.State, to); err != nil {
		return err
	}
	return s.st.UpdateMediaItemState(ctx, itemID, to, failureKind)
}

func formatExpire(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
