package library

import (
	"context"
	"fmt"
	"strings"

	"pandanexus/internal/ratelimit"
	"pandanexus/internal/store"
)

// PickcodeEntry 是 115 列目录返回的一条（最小字段集，避免 library 依赖 netdisk）。
//
// ID 语义随 netdisk.Entry：文件条目是 115 file id（fid），目录条目是该目录的 cid
// （逐级下钻解析目录时要用它）。
type PickcodeEntry struct {
	ID       string // 115 file id（fid）；目录条目为该目录 cid
	Name     string // 文件名
	PickCode string // 115 pickcode（取直链标识）
	IsDir    bool
}

// PickcodeLister 是回填 pickcode 所需的 115 列目录能力（netdisk.P115 适配器或假实现）。
type PickcodeLister interface {
	ListDir(ctx context.Context, cookie, cid string) ([]PickcodeEntry, error)
}

// PickcodeListerFunc 把普通函数适配成 PickcodeLister（便于把 netdisk.P115 现场接进来）。
type PickcodeListerFunc func(ctx context.Context, cookie, cid string) ([]PickcodeEntry, error)

// ListDir 实现 PickcodeLister。
func (f PickcodeListerFunc) ListDir(ctx context.Context, cookie, cid string) ([]PickcodeEntry, error) {
	return f(ctx, cookie, cid)
}

// BackfillResult 是回填统计。
type BackfillResult struct {
	Scanned int // 扫描的条目数
	Matched int // 在 115 目录里找到同名文件且拿到 pickcode
	Updated int // 成功回填的条目数
	Skipped int // 已有 pickcode 而跳过
	Failed  int // 失败（列目录或回填报错）
}

// backfillLimiterCfg 是回填时 115 列目录调用的节流参数（BR-R1：单并发 + 间隔抖动 + 失败指数退避）。
// 变量形式便于测试替换成不限速配置。
var backfillLimiterCfg = ratelimit.DefaultConfig()

// BackfillPickcodes 用 115 列目录结果回填条目的 pickcode 与 file id。
//
// rootCID 是 115「已整理」根目录 cid；limit<=0 表示不限制条目数。
// 条目的 115 侧路径取自其 organize_task.target_path；按「目录 + 文件名」精确匹配。
//
// 只回填 pickcode 与 file id：不改条目状态、不建 strm_link（那是入库阶段的事）。
// 单条失败（列目录失败、115 侧路径不存在、文件无 pickcode、回填报错）计入 Failed 并继续下一条；
// ctx 取消时立即返回已完成统计与 ctx.Err()。
func (s *Service) BackfillPickcodes(ctx context.Context, lister PickcodeLister, cookie, rootCID string, limit int) (BackfillResult, error) {
	var res BackfillResult
	if lister == nil {
		return res, fmt.Errorf("library: 回填需要 115 列目录能力")
	}
	if s == nil || s.st == nil {
		return res, fmt.Errorf("library: store 未配置")
	}
	cands, err := s.st.ListMediaItemsMissingPickcode(ctx, limit)
	if err != nil {
		return res, err
	}
	r := &pickcodeResolver{
		lister:  lister,
		cookie:  cookie,
		limiter: ratelimit.New(backfillLimiterCfg),
		dirs:    map[string][]PickcodeEntry{},
	}
	for _, cand := range cands {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Scanned++
		dir, _ := splitTargetPath(cand.TargetPath)
		entries, err := r.dirEntries(ctx, rootCID, dir)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.Failed++
			continue
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		hit := findEntryByNames(entries, candidateNames(cand))
		if hit == nil || hit.PickCode == "" {
			res.Failed++
			continue
		}
		res.Matched++
		n, err := s.st.UpdateMediaItemPickcodeAndFileID(ctx, cand.MediaItemID, hit.PickCode, hit.ID)
		if err != nil {
			res.Failed++
			continue
		}
		if n == 0 {
			// 条目已有 pickcode（并发回填或先前已填）→ 跳过，不覆盖。
			res.Skipped++
			continue
		}
		res.Updated++
	}
	return res, nil
}

// pickcodeResolver 逐级解析 115 目录并缓存目录内容（同一目录只列一次）。
type pickcodeResolver struct {
	lister  PickcodeLister
	cookie  string
	limiter *ratelimit.Limiter
	dirs    map[string][]PickcodeEntry // cid → 目录条目
}

// dirEntries 按相对目录路径逐级下钻，返回叶子目录下的条目列表。
func (r *pickcodeResolver) dirEntries(ctx context.Context, rootCID, dir string) ([]PickcodeEntry, error) {
	cid := rootCID
	for _, seg := range strings.Split(dir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		entries, err := r.listDir(ctx, cid)
		if err != nil {
			return nil, err
		}
		next := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				next = e.ID
				break
			}
		}
		if next == "" {
			return nil, fmt.Errorf("library: 115 目录不存在: %s", seg)
		}
		cid = next
	}
	return r.listDir(ctx, cid)
}

// listDir 列目录（带节流与缓存）。
func (r *pickcodeResolver) listDir(ctx context.Context, cid string) ([]PickcodeEntry, error) {
	if cid == "" {
		cid = "0"
	}
	if entries, ok := r.dirs[cid]; ok {
		return entries, nil
	}
	var out []PickcodeEntry
	err := r.limiter.Do(ctx, func() error {
		entries, err := r.lister.ListDir(ctx, r.cookie, cid)
		if err != nil {
			return err
		}
		out = entries
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []PickcodeEntry{}
	}
	r.dirs[cid] = out
	return out, nil
}

// candidateNames 给出该条目在 115 侧可能用到的文件名（按优先级）：
//
//  1. target_path 的规范名（中枢侧命名，mover 确实改了名时用得上）；
//  2. src_path 的原始名（BR-3 只规范目录与中枢侧命名，**115 侧文件保留原名** → 常态是这个）。
//
// 目录一律取 target_path 的目录部分（文件已被移动到分类后的目录里）。
func candidateNames(cand store.BackfillCandidate) []string {
	_, targetName := splitTargetPath(cand.TargetPath)
	_, srcName := splitTargetPath(cand.SrcPath)
	names := make([]string, 0, 2)
	for _, n := range []string{targetName, srcName} {
		if n == "" {
			continue
		}
		dup := false
		for _, seen := range names {
			if seen == n {
				dup = true
				break
			}
		}
		if !dup {
			names = append(names, n)
		}
	}
	return names
}

// findEntryByNames 在目录条目里按候选文件名依次精确匹配（非目录项）。
func findEntryByNames(entries []PickcodeEntry, names []string) *PickcodeEntry {
	for _, n := range names {
		if hit := findEntryByName(entries, n); hit != nil {
			return hit
		}
	}
	return nil
}

// findEntryByName 在目录条目里按文件名精确匹配（非目录项）。
func findEntryByName(entries []PickcodeEntry, name string) *PickcodeEntry {
	if name == "" {
		return nil
	}
	for i := range entries {
		if entries[i].IsDir {
			continue
		}
		if entries[i].Name == name {
			return &entries[i]
		}
	}
	return nil
}

// splitTargetPath 把 115 侧相对路径拆成「目录相对路径 + 文件名」。
func splitTargetPath(p string) (dir, name string) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.Trim(p, "/")
	if p == "" {
		return "", ""
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}
