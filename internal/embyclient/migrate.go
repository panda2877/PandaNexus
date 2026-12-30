// migrate.go 是 BR-12（迁移与切换）的 Emby 侧只读辅助：
//   - V-3 / BR-A10 判定基础：观看进度与收藏指纹（ExtractProgress）、
//     稳定摘要（ProgressDigest）、前后差异（DiffProgress）与保留率（RetentionRate）；
//   - 迁移前配置目录快照（ConfigDirDigest / ConfigDirDigestWithOptions）。
//
// 全部只读：只用 GET（Emby HTTP API）与本地文件读取；错误文本里的 API Key
// 一律经 scrub 打码，不写日志。
package embyclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// progressPageLimit 是拉取用户条目时的分页大小（Emby 支持 Limit/StartIndex）。
const progressPageLimit = 500

// progressMaxPages 是分页循环的安全上限，避免异常响应（忽略 StartIndex）导致死循环。
const progressMaxPages = 10000

// ProgressFingerprint 是单个用户对单个 Emby 条目的进度/收藏指纹。
//
// 稳定排序键为 (UserID, ItemID)；UserName / ItemName / ItemType 供报告可读
// （ItemName 在迁移前后可能因元数据刷新变化，不参与保留率判定）。
type ProgressFingerprint struct {
	UserID         string `json:"user_id"`
	UserName       string `json:"user_name"`
	ItemID         string `json:"item_id"`
	ItemName       string `json:"item_name"`
	ItemType       string `json:"item_type"`
	Played         bool   `json:"played"`
	PositionTicks  int64  `json:"position_ticks"`
	IsFavorite     bool   `json:"is_favorite"`
	LastPlayedDate string `json:"last_played_date"`
}

// embyUser 是 GET /Users 响应里的用户条目（只取需要的字段）。
type embyUser struct {
	Id   string `json:"Id"`
	Name string `json:"Name"`
}

// embyUserData 是条目响应里的 UserData 段（Emby BaseItemDto.UserData）。
type embyUserData struct {
	Played                bool   `json:"Played"`
	PlaybackPositionTicks int64  `json:"PlaybackPositionTicks"`
	IsFavorite            bool   `json:"IsFavorite"`
	LastPlayedDate        string `json:"LastPlayedDate"`
}

// embyProgressItem 是 GET /Users/{id}/Items 响应里的条目。
type embyProgressItem struct {
	Id       string       `json:"Id"`
	Name     string       `json:"Name"`
	Type     string       `json:"Type"`
	UserData embyUserData `json:"UserData"`
}

// embyProgressResponse 是标准响应：{Items: [...], TotalRecordCount: N}。
// 另容忍直接返回数组的响应（见 parseProgressPage）。
type embyProgressResponse struct {
	Items            []embyProgressItem `json:"Items"`
	TotalRecordCount int                `json:"TotalRecordCount"`
}

// ExtractProgress 拉取所有用户的观看进度与收藏指纹。
//
// 流程：GET /Users 取用户列表 → 对每个用户分页
// GET /Users/{id}/Items?Recursive=true&IncludeItemTypes=Movie,Episode&Fields=UserData
// （StartIndex/Limit 分页）→ 取 Items[].UserData 的
// Played / PlaybackPositionTicks / IsFavorite / LastPlayedDate。
// 结果按 (UserID, ItemID) 稳定排序。无用户时返回空切片、无错误。
func (c *Client) ExtractProgress(ctx context.Context) ([]ProgressFingerprint, error) {
	if c == nil {
		return nil, fmt.Errorf("embyclient: 客户端未初始化")
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("embyclient: 未配置 emby.base_url")
	}
	body, err := c.getJSON(ctx, usersPath, c.timeoutClient(0))
	if err != nil {
		return nil, err
	}
	var users []embyUser
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &users); err != nil {
			return nil, fmt.Errorf("embyclient: 解析 %s 响应失败: %w", usersPath, err)
		}
	}
	out := make([]ProgressFingerprint, 0)
	for _, u := range users {
		uid := strings.TrimSpace(u.Id)
		if uid == "" {
			continue
		}
		fps, err := c.extractUserProgress(ctx, uid, strings.TrimSpace(u.Name))
		if err != nil {
			return nil, err
		}
		out = append(out, fps...)
	}
	sortProgress(out)
	return out, nil
}

// extractUserProgress 分页拉取单个用户的条目 UserData。
func (c *Client) extractUserProgress(ctx context.Context, uid, userName string) ([]ProgressFingerprint, error) {
	var out []ProgressFingerprint
	start := 0
	for page := 0; page < progressMaxPages; page++ {
		q := url.Values{}
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Movie,Episode")
		q.Set("Fields", "UserData")
		q.Set("StartIndex", strconv.Itoa(start))
		q.Set("Limit", strconv.Itoa(progressPageLimit))
		p := fmt.Sprintf(userItemsPath, url.PathEscape(uid)) + "?" + q.Encode()
		body, err := c.getJSON(ctx, p, c.timeoutClient(0))
		if err != nil {
			return nil, err
		}
		items, total, err := parseProgressPage(body)
		if err != nil {
			return nil, fmt.Errorf("embyclient: 解析用户 %s 的条目响应失败: %w", uid, err)
		}
		for _, it := range items {
			id := strings.TrimSpace(it.Id)
			if id == "" {
				continue
			}
			out = append(out, ProgressFingerprint{
				UserID:         uid,
				UserName:       userName,
				ItemID:         id,
				ItemName:       strings.TrimSpace(it.Name),
				ItemType:       strings.TrimSpace(it.Type),
				Played:         it.UserData.Played,
				PositionTicks:  it.UserData.PlaybackPositionTicks,
				IsFavorite:     it.UserData.IsFavorite,
				LastPlayedDate: strings.TrimSpace(it.UserData.LastPlayedDate),
			})
		}
		start += len(items)
		if len(items) == 0 {
			break
		}
		// 有 TotalRecordCount 时按它收敛；没有（0）时以不足一页作为结束条件。
		if total > 0 {
			if start >= total {
				break
			}
		} else if len(items) < progressPageLimit {
			break
		}
	}
	return out, nil
}

// parseProgressPage 解析条目分页响应；兼容两种形态：
//   - 标准对象 {"Items":[...],"TotalRecordCount":N}
//   - 直接数组 [...]（容错，视作单页完整结果）
func parseProgressPage(body []byte) ([]embyProgressItem, int, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, 0, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []embyProgressItem
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, 0, err
		}
		return items, len(items), nil
	}
	var res embyProgressResponse
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, 0, err
	}
	return res.Items, res.TotalRecordCount, nil
}

// sortProgress 按稳定键 (UserID, ItemID) 排序，再以 ItemName/ItemType 兜底保证确定性。
func sortProgress(fps []ProgressFingerprint) {
	sort.SliceStable(fps, func(i, j int) bool {
		a, b := fps[i], fps[j]
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		if a.ItemID != b.ItemID {
			return a.ItemID < b.ItemID
		}
		if a.ItemName != b.ItemName {
			return a.ItemName < b.ItemName
		}
		return a.ItemType < b.ItemType
	})
}

// ProgressDigest 对指纹集合计算稳定 sha256 hex 摘要。
//
// 入口先复制并排序（顺序无关），用固定字段顺序的规范 JSON（无多余空白）计算摘要；
// nil 与空切片等价。同输入同摘要，任一条目字段变化摘要即变。
func ProgressDigest(fps []ProgressFingerprint) string {
	cp := make([]ProgressFingerprint, len(fps))
	copy(cp, fps)
	sortProgress(cp)
	if cp == nil {
		cp = []ProgressFingerprint{}
	}
	b, _ := json.Marshal(cp)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// 差异字段名常量。
const (
	DiffFieldMissing       = "missing"
	DiffFieldExtra         = "extra"
	DiffFieldPlayed        = "Played"
	DiffFieldPositionTicks = "PositionTicks"
	DiffFieldIsFavorite    = "IsFavorite"
)

// ProgressDiff 是迁移前后进度/收藏的一条差异。
//
//	missing : before 有而 after 无（Field=missing，Before 为状态描述，After 为空）
//	extra   : after 多出（Field=extra，Before 为空，After 为状态描述）
//	changed : 同一条目某字段不同（Field=Played/PositionTicks/IsFavorite，每个字段一条）
type ProgressDiff struct {
	UserID   string `json:"user_id"`
	ItemID   string `json:"item_id"`
	ItemName string `json:"item_name"`
	Field    string `json:"field"`
	Before   string `json:"before"`
	After    string `json:"after"`
}

func progressKey(userID, itemID string) string {
	return userID + "\x00" + itemID
}

func describeState(f ProgressFingerprint) string {
	return fmt.Sprintf("played=%t,position_ticks=%d,is_favorite=%t",
		f.Played, f.PositionTicks, f.IsFavorite)
}

// DiffProgress 比较迁移前后的指纹集合：
//   - before 中有而 after 无 → missing；
//   - 两边都有但 Played / PositionTicks / IsFavorite 任一不同 → changed（每个不同字段一条）；
//   - after 多出 → extra。
//
// 输出顺序稳定：先按 after/before 的 (UserID, ItemID) 排序遍历。
func DiffProgress(before, after []ProgressFingerprint) (missing, changed, extra []ProgressDiff) {
	b := make([]ProgressFingerprint, len(before))
	copy(b, before)
	sortProgress(b)
	a := make([]ProgressFingerprint, len(after))
	copy(a, after)
	sortProgress(a)

	bMap := make(map[string]ProgressFingerprint, len(b))
	for _, f := range b {
		bMap[progressKey(f.UserID, f.ItemID)] = f
	}
	aMap := make(map[string]ProgressFingerprint, len(a))
	for _, f := range a {
		aMap[progressKey(f.UserID, f.ItemID)] = f
	}

	for _, f := range b {
		k := progressKey(f.UserID, f.ItemID)
		af, ok := aMap[k]
		if !ok {
			missing = append(missing, ProgressDiff{
				UserID:   f.UserID,
				ItemID:   f.ItemID,
				ItemName: f.ItemName,
				Field:    DiffFieldMissing,
				Before:   describeState(f),
			})
			continue
		}
		name := af.ItemName
		if name == "" {
			name = f.ItemName
		}
		if f.Played != af.Played {
			changed = append(changed, ProgressDiff{
				UserID:   f.UserID,
				ItemID:   f.ItemID,
				ItemName: name,
				Field:    DiffFieldPlayed,
				Before:   strconv.FormatBool(f.Played),
				After:    strconv.FormatBool(af.Played),
			})
		}
		if f.PositionTicks != af.PositionTicks {
			changed = append(changed, ProgressDiff{
				UserID:   f.UserID,
				ItemID:   f.ItemID,
				ItemName: name,
				Field:    DiffFieldPositionTicks,
				Before:   strconv.FormatInt(f.PositionTicks, 10),
				After:    strconv.FormatInt(af.PositionTicks, 10),
			})
		}
		if f.IsFavorite != af.IsFavorite {
			changed = append(changed, ProgressDiff{
				UserID:   f.UserID,
				ItemID:   f.ItemID,
				ItemName: name,
				Field:    DiffFieldIsFavorite,
				Before:   strconv.FormatBool(f.IsFavorite),
				After:    strconv.FormatBool(af.IsFavorite),
			})
		}
	}
	for _, f := range a {
		k := progressKey(f.UserID, f.ItemID)
		if _, ok := bMap[k]; !ok {
			extra = append(extra, ProgressDiff{
				UserID:   f.UserID,
				ItemID:   f.ItemID,
				ItemName: f.ItemName,
				Field:    DiffFieldExtra,
				After:    describeState(f),
			})
		}
	}
	return missing, changed, extra
}

// progressStateMatches 判断 before 条目在 after 中是否完全一致（存在且三个状态字段相同）。
func progressStateMatches(before, after ProgressFingerprint) bool {
	return before.Played == after.Played &&
		before.PositionTicks == after.PositionTicks &&
		before.IsFavorite == after.IsFavorite
}

// RetentionRate 计算 BR-A10 的进度与收藏保留率：
// (before 中在 after 存在且 Played/PositionTicks/IsFavorite 完全一致的条目数) / len(before)；
// before 为空返回 1（无条目可丢失）。
func RetentionRate(before, after []ProgressFingerprint) float64 {
	if len(before) == 0 {
		return 1
	}
	aMap := make(map[string]ProgressFingerprint, len(after))
	for _, f := range after {
		aMap[progressKey(f.UserID, f.ItemID)] = f
	}
	matched := 0
	for _, f := range before {
		af, ok := aMap[progressKey(f.UserID, f.ItemID)]
		if ok && progressStateMatches(f, af) {
			matched++
		}
	}
	return float64(matched) / float64(len(before))
}

// RetentionReport 是迁移保留率及差异汇总，供演练/验收报告使用。
type RetentionReport struct {
	BeforeCount int            `json:"before_count"`
	AfterCount  int            `json:"after_count"`
	Matched     int            `json:"matched"`
	Rate        float64        `json:"rate"`
	Missing     []ProgressDiff `json:"missing"`
	Changed     []ProgressDiff `json:"changed"`
	Extra       []ProgressDiff `json:"extra"`
}

// BuildRetentionReport 汇总保留率与三类差异（rate = Matched / BeforeCount，BeforeCount=0 时 rate=1）。
func BuildRetentionReport(before, after []ProgressFingerprint) RetentionReport {
	missing, changed, extra := DiffProgress(before, after)
	rate := RetentionRate(before, after)
	matched := 0
	if len(before) > 0 {
		matched = int(rate*float64(len(before)) + 0.5)
	}
	return RetentionReport{
		BeforeCount: len(before),
		AfterCount:  len(after),
		Matched:     matched,
		Rate:        rate,
		Missing:     missing,
		Changed:     changed,
		Extra:       extra,
	}
}

// ConfigDirSummary 是 Emby 配置目录的内容摘要（BR-12.3 迁移前现状快照）。
//
// Files 是 相对路径（/ 分隔）→ sha256 hex；TreeDigest 是排序后的
// 「相对路径\0sha256\n」串的 sha256；Skipped 记录被排除的目录相对路径。
type ConfigDirSummary struct {
	Root       string            `json:"root"`
	Files      map[string]string `json:"files"`
	TreeDigest string            `json:"tree_digest"`
	TotalBytes int64             `json:"total_bytes"`
	Skipped    []string          `json:"skipped"`
}

// ConfigDirOptions 控制目录摘要的排除规则。
//
// ExcludeDirs 为按目录名（basename）匹配的排除列表；nil 时用默认列表
// ["cache", "log", "logs", "transcodes"]。显式传空切片 []string{} 表示不排除任何目录
// （如需纳入 metadata 之外的全部目录，可用默认值——默认不排除 metadata，逐文件计算）。
type ConfigDirOptions struct {
	ExcludeDirs []string
}

// defaultConfigExcludeDirs 是容易重建/易变的 Emby 运行期目录（不纳入一致性判定）。
func defaultConfigExcludeDirs() []string {
	return []string{"cache", "log", "logs", "transcodes"}
}

// ConfigDirDigest 递归计算 Emby 配置目录摘要（默认排除 cache/log/logs/transcodes）。
func ConfigDirDigest(dir string) (ConfigDirSummary, error) {
	return ConfigDirDigestWithOptions(dir, ConfigDirOptions{})
}

// ConfigDirDigestWithOptions 递归计算目录摘要：
//   - 每个常规文件算 sha256 并累计字节数（相对路径以 / 分隔）；
//   - 目录名命中排除列表时整目录跳过并记入 Skipped；
//   - 读取/权限错误直接返回错误（不静默忽略）；
//   - 目录为空（或排除后无任何文件）返回明确错误，避免把空路径误当有效快照。
func ConfigDirDigestWithOptions(dir string, opts ConfigDirOptions) (ConfigDirSummary, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: 配置目录为空")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: 解析配置目录 %s 失败: %w", dir, err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: 读取配置目录失败: %w", err)
	}
	if !info.IsDir() {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: %s 不是目录", root)
	}
	excludes := opts.ExcludeDirs
	if excludes == nil {
		excludes = defaultConfigExcludeDirs()
	}
	excludeSet := make(map[string]struct{}, len(excludes))
	for _, e := range excludes {
		e = strings.TrimSpace(e)
		if e != "" {
			excludeSet[e] = struct{}{}
		}
	}

	files := make(map[string]string)
	var skipped []string
	var total int64

	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if _, ex := excludeSet[d.Name()]; ex {
				skipped = append(skipped, relSlash)
				return fs.SkipDir
			}
			return nil
		}
		// 仅处理常规文件；链接/设备等非常规条目跳过并记录，避免跟随导出环。
		if !d.Type().IsRegular() {
			skipped = append(skipped, relSlash)
			return nil
		}
		f, oerr := os.Open(p)
		if oerr != nil {
			return fmt.Errorf("embyclient: 打开 %s 失败: %w", relSlash, oerr)
		}
		h := sha256.New()
		n, cerr := io.Copy(h, f)
		closeErr := f.Close()
		if cerr != nil {
			return fmt.Errorf("embyclient: 读取 %s 失败: %w", relSlash, cerr)
		}
		if closeErr != nil {
			return fmt.Errorf("embyclient: 关闭 %s 失败: %w", relSlash, closeErr)
		}
		files[relSlash] = hex.EncodeToString(h.Sum(nil))
		total += n
		return nil
	})
	if walkErr != nil {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: 遍历配置目录失败: %w", walkErr)
	}
	if len(files) == 0 {
		return ConfigDirSummary{}, fmt.Errorf("embyclient: 配置目录 %s 没有可摘要的文件", root)
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var tree strings.Builder
	for _, p := range paths {
		tree.WriteString(p)
		tree.WriteByte(0)
		tree.WriteString(files[p])
		tree.WriteByte('\n')
	}
	treeSum := sha256.Sum256([]byte(tree.String()))
	sort.Strings(skipped)
	if skipped == nil {
		skipped = []string{}
	}
	return ConfigDirSummary{
		Root:       root,
		Files:      files,
		TreeDigest: hex.EncodeToString(treeSum[:]),
		TotalBytes: total,
		Skipped:    skipped,
	}, nil
}
