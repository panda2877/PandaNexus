// fix.go BR-8 的一次性初始化写入（BR-8.6）：把破坏不变量的开关改回安全值并留审计。
//
// 规则：运行期只读、只告警；只有部署/迁移阶段允许一次性写入，且每次写入都要落
// emby_sync_audit（谁、何时、把哪个开关从什么改成什么、为什么）。
//
// 三个写接口的契约（2026-12-30 在 xibei16g 的 Emby 4.10.3 实测）：
//
//	库选项   POST /Library/VirtualFolders/LibraryOptions   {"Id":"<Guid>","LibraryOptions":{...}}
//	系统配置 POST /System/Configuration/Partial            {"<key>": <value>, ...}
//	用户策略 POST /Users/{id}/Policy                        平铺策略对象（必须去掉 AuthenticationProviderId）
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

// Fix 是一条待修的不变量破坏项。
type Fix struct {
	Scope  string // library | system | policy
	Target string // 库名 / 用户名（system 为空）
	ID     string // 库 Guid / 用户 Id（system 为空）
	Field  string
	Old    string
	New    string
	Reason string
}

// String 返回一行可读描述（CLI 输出用）。
func (f Fix) String() string {
	t := f.Target
	if t == "" {
		t = "全局"
	}
	return fmt.Sprintf("%s / %s.%s: %s → %s（%s）", f.Scope, t, f.Field, f.Old, f.New, f.Reason)
}

// PlanFixes 读取当前取值，算出需要改的开关（只算真正违规的）。
// withTranscode=true 时把 INV-2 的转码开关一并纳入（默认不纳入：影响播放能力，属用户决策）。
func PlanFixes(ctx context.Context, insp *EmbyInspector, withTranscode bool) ([]Fix, error) {
	var fixes []Fix

	folders, err := insp.LibraryOptions(ctx)
	if err != nil {
		return nil, fmt.Errorf("guard: 读取库选项失败: %w", err)
	}
	for _, f := range folders {
		for _, r := range inv1LibraryRules {
			v, ok := f.LibraryOptions[r.Name]
			if !ok || !r.Bad(v) {
				continue
			}
			fixes = append(fixes, Fix{
				Scope: "library", Target: f.Name, ID: f.Guid, Field: r.Name,
				Old: formatValue(v), New: formatValue(r.FixVal), Reason: r.Why,
			})
		}
		// TypeOptions：勾选了下载器 → 计划清空（真正决定 Emby 会不会去外网刮）
		if raw, ok := f.LibraryOptions["TypeOptions"]; ok {
			if list, ok := raw.([]any); ok && typeOptionsHaveFetchers(list) {
				oldJSON, _ := json.Marshal(list)
				newJSON, _ := json.Marshal(clearTypeOptionFetchers(list))
				fixes = append(fixes, Fix{
					Scope: "library", Target: f.Name, ID: f.Guid, Field: "TypeOptions",
					Old: string(oldJSON), New: string(newJSON),
					Reason: "按类型勾选了元数据/图片下载器（Emby 会去外网抓取）",
				})
			}
		}
	}

	cfg, err := insp.SystemConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("guard: 读取系统配置失败: %w", err)
	}
	for _, r := range inv1ServerRules {
		v, ok := cfg[r.Name]
		if !ok || !r.Bad(v) {
			continue
		}
		fixes = append(fixes, Fix{
			Scope: "system", Field: r.Name,
			Old: formatValue(v), New: formatValue(r.FixVal), Reason: r.Why,
		})
	}

	users, err := insp.UserPolicies(ctx)
	if err != nil {
		return nil, fmt.Errorf("guard: 读取用户策略失败: %w", err)
	}
	rules := append([]fieldRule{}, inv1UserRules...)
	if withTranscode {
		rules = append(rules, inv2UserRules...)
	}
	for _, u := range users {
		for _, r := range rules {
			v, ok := u.Policy[r.Name]
			if !ok || !r.Bad(v) {
				continue
			}
			fixes = append(fixes, Fix{
				Scope: "policy", Target: u.Name, ID: u.Id, Field: r.Name,
				Old: formatValue(v), New: formatValue(r.FixVal), Reason: r.Why,
			})
		}
	}
	return fixes, nil
}

// ApplyFixes 执行修复并写审计记录（audit 可为 nil 时不落库）。
// 返回实际改动的条数。
func ApplyFixes(ctx context.Context, insp *EmbyInspector, fixes []Fix, operator, reason string, audit AuditSink) (int, error) {
	applied := 0
	// 按作用域合并，避免同一库/用户重复回写。
	libFix := map[string][]Fix{}
	sysFix := map[string]any{}
	polFix := map[string][]Fix{}
	for _, f := range fixes {
		switch f.Scope {
		case "library":
			libFix[f.ID] = append(libFix[f.ID], f)
		case "system":
			sysFix[f.Field] = parseFixValue(f.New, f.Field)
		case "policy":
			polFix[f.ID] = append(polFix[f.ID], f)
		}
	}

	for guid, fs := range libFix {
		opts, err := insp.LibraryOptionsByID(ctx, guid)
		if err != nil {
			return applied, err
		}
		for _, f := range fs {
			opts[f.Field] = parseFixValue(f.New, f.Field)
		}
		if err := insp.SetLibraryOptions(ctx, guid, opts); err != nil {
			return applied, err
		}
		for _, f := range fs {
			applied++
			if audit != nil {
				_ = audit.Write(ctx, operator, f.Scope+"."+f.Field, f.Old, f.New, reason+"；"+f.Reason)
			}
		}
	}

	if len(sysFix) > 0 {
		if err := insp.SetSystemConfigPartial(ctx, sysFix); err != nil {
			return applied, err
		}
		for _, f := range fixes {
			if f.Scope != "system" {
				continue
			}
			applied++
			if audit != nil {
				_ = audit.Write(ctx, operator, f.Scope+"."+f.Field, f.Old, f.New, reason+"；"+f.Reason)
			}
		}
	}

	for uid, fs := range polFix {
		policy, err := insp.UserPolicyByID(ctx, uid)
		if err != nil {
			return applied, err
		}
		for _, f := range fs {
			policy[f.Field] = parseFixValue(f.New, f.Field)
		}
		if err := insp.SetUserPolicy(ctx, uid, policy); err != nil {
			return applied, err
		}
		for _, f := range fs {
			applied++
			if audit != nil {
				_ = audit.Write(ctx, operator, f.Scope+"."+f.Field, f.Old, f.New, reason+"；"+f.Reason)
			}
		}
	}
	return applied, nil
}

// AuditSink 是一次性写入的审计落库口（生产实现写 emby_sync_audit）。
type AuditSink interface {
	Write(ctx context.Context, operator, switchName, oldVal, newVal, reason string) error
}

// parseFixValue 把目标值字符串转回合适的类型（布尔/数值/列表/JSON 数组）。
func parseFixValue(s, field string) any {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true":
		return true
	case "false":
		return false
	case "[]":
		return []any{}
	}
	if n, err := json.Number(s).Int64(); err == nil {
		return n
	}
	if strings.HasPrefix(strings.TrimSpace(s), "[") {
		var arr []any
		if err := json.Unmarshal([]byte(s), &arr); err == nil {
			return arr
		}
	}
	return s
}

// typeOptionsHaveFetchers 判断 TypeOptions 里是否有类型勾选了元数据/图片下载器。
func typeOptionsHaveFetchers(list []any) bool {
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"MetadataFetchers", "ImageFetchers"} {
			if v, has := m[key]; has && listNonEmpty(v) {
				return true
			}
		}
	}
	return false
}

// clearTypeOptionFetchers 复制一份 TypeOptions 并清空各类型的下载器勾选。
func clearTypeOptionFetchers(list []any) []any {
	out := make([]any, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		cp := map[string]any{}
		for k, v := range m {
			cp[k] = v
		}
		for _, key := range []string{"MetadataFetchers", "ImageFetchers"} {
			if _, has := cp[key]; has {
				cp[key] = []any{}
			}
		}
		out = append(out, cp)
	}
	return out
}

// ---------- Inspector 的读写辅助 ----------

// embyLibrary 是库选项的读取视图（Id 可能是 ItemId 或 Guid，写入用 Guid）。
type embyLibrary struct {
	Name           string         `json:"Name"`
	ItemId         string         `json:"ItemId"`
	Id             string         `json:"Id"`
	Guid           string         `json:"Guid"`
	LibraryOptions map[string]any `json:"LibraryOptions"`
}

// LibraryOptions 读取全部库的选项。
func (i *EmbyInspector) LibraryOptions(ctx context.Context) ([]embyLibrary, error) {
	var raw []embyLibrary
	if err := i.getJSON(ctx, "/Library/VirtualFolders", &raw); err != nil {
		return nil, err
	}
	for k := range raw {
		if raw[k].Guid == "" {
			raw[k].Guid = raw[k].Id
		}
	}
	return raw, nil
}

// LibraryOptionsByID 按 Guid 取某个库的选项。
func (i *EmbyInspector) LibraryOptionsByID(ctx context.Context, guid string) (map[string]any, error) {
	libs, err := i.LibraryOptions(ctx)
	if err != nil {
		return nil, err
	}
	for _, l := range libs {
		if l.Guid == guid || l.Id == guid || l.ItemId == guid {
			return l.LibraryOptions, nil
		}
	}
	return nil, fmt.Errorf("guard: 找不到库 %s", guid)
}

// SetLibraryOptions 写回某个库的选项（回写完整对象，避免丢字段）。
func (i *EmbyInspector) SetLibraryOptions(ctx context.Context, guid string, opts map[string]any) error {
	body, err := json.Marshal(map[string]any{"Id": guid, "LibraryOptions": opts})
	if err != nil {
		return err
	}
	return i.post(ctx, "/Library/VirtualFolders/LibraryOptions", body)
}

// SystemConfig 读取系统配置。
func (i *EmbyInspector) SystemConfig(ctx context.Context) (map[string]any, error) {
	var cfg map[string]any
	if err := i.getJSON(ctx, "/System/Configuration", &cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// SetSystemConfigPartial 局部更新系统配置（只写给定键）。
func (i *EmbyInspector) SetSystemConfigPartial(ctx context.Context, kv map[string]any) error {
	body, err := json.Marshal(kv)
	if err != nil {
		return err
	}
	return i.post(ctx, "/System/Configuration/Partial", body)
}

// UserPolicies 读取全部用户的策略。
func (i *EmbyInspector) UserPolicies(ctx context.Context) ([]embyUser, error) {
	var users []embyUser
	if err := i.getJSON(ctx, "/Users", &users); err != nil {
		return nil, err
	}
	return users, nil
}

// UserPolicyByID 取某个用户的策略。
func (i *EmbyInspector) UserPolicyByID(ctx context.Context, id string) (map[string]any, error) {
	users, err := i.UserPolicies(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if u.Id == id || u.Name == id {
			return u.Policy, nil
		}
	}
	return nil, fmt.Errorf("guard: 找不到用户 %s", id)
}

// SetUserPolicy 写回用户策略（去掉 AuthenticationProviderId：Emby 不接受该字段回写）。
func (i *EmbyInspector) SetUserPolicy(ctx context.Context, userID string, policy map[string]any) error {
	clean := map[string]any{}
	for k, v := range policy {
		if k == "AuthenticationProviderId" {
			continue
		}
		clean[k] = v
	}
	body, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	return i.post(ctx, "/Users/"+userID+"/Policy", body)
}

// post 发一个写请求（期望 2xx）。
func (i *EmbyInspector) post(ctx context.Context, path string, body []byte) error {
	u := i.BaseURL + path
	if i.APIKey != "" {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "api_key=" + i.APIKey
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("guard: 构造请求 %s 失败: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := i.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("guard: 写入 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("guard: 写入 %s 返回 HTTP %d: %s", path, resp.StatusCode, truncate(string(rb), 200))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
