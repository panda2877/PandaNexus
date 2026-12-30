package netdisk

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// 配额字段的宽容解析（115 / 夸克共用）。
//
// 两家接口返回的容量数值形态不统一：可能是数字、数字字符串，也可能是 {"size":123} 这类对象；
// 字段名同样是推断的（见 p115_space.go / quark_quota.go 注释），所以这里给出一组候选键做宽容匹配。
// 约定：**只有确实解析到 total 与 used（或 total 与 free）才算成功**，缺字段一律返回 ok=false 由调用方报错，
// 绝不返回 0 冒充「已用 0 字节」。

// quotaTotalKeys / quotaUsedKeys / quotaFreeKeys 是容量字段的候选键（按优先级）。
var (
	quotaTotalKeys = []string{"total_capacity", "total_space", "space_total", "total_size", "totalSize", "all_total", "capacity", "total"}
	quotaUsedKeys  = []string{"used_capacity", "use_capacity", "used_space", "used_size", "usedSize", "all_used", "used"}
	quotaFreeKeys  = []string{"free_capacity", "remain_capacity", "remaining", "remain", "all_remain", "free", "left"}
)

// quotaNestedKeys 是配额数据可能被再包一层的候选对象键。
var quotaNestedKeys = []string{"space", "capacity", "quota", "storage", "info", "member", "data"}

// flexInt64 宽容解析一个 JSON 值成 int64：数字 / 数字字符串 / 含 size 等键的对象。
func flexInt64(raw json.RawMessage) (int64, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, false
	}
	return flexInt64Any(v)
}

// flexInt64Any 宽容解析已解码的 any 值成 int64。
func flexInt64Any(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f), true
		}
	case map[string]any:
		for _, k := range []string{"size", "total", "used", "remain", "remaining", "free", "bytes", "value"} {
			if sub, ok := x[k]; ok {
				if n, ok := flexInt64Any(sub); ok {
					return n, true
				}
			}
		}
	}
	return 0, false
}

// pickQuotaField 在 data 里按候选键找第一个能解析成 int64 的值。
func pickQuotaField(data map[string]any, keys []string) (int64, bool) {
	for _, k := range keys {
		if v, ok := data[k]; ok {
			if n, ok := flexInt64Any(v); ok {
				return n, true
			}
		}
	}
	return 0, false
}

// parseQuotaFields 从已解包的数据对象里解析 (total, used, free)。缺 total 或缺 used/free 返回 ok=false。
func parseQuotaFields(data json.RawMessage) (total, used, free int64, ok bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, 0, 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return 0, 0, 0, false
	}
	candidates := []map[string]any{top}
	for _, k := range quotaNestedKeys {
		if sub, ok := top[k].(map[string]any); ok {
			candidates = append(candidates, sub)
		}
	}
	for _, m := range candidates {
		t, okT := pickQuotaField(m, quotaTotalKeys)
		if !okT || t <= 0 {
			continue
		}
		u, okU := pickQuotaField(m, quotaUsedKeys)
		f, okF := pickQuotaField(m, quotaFreeKeys)
		if !okU && okF {
			u = t - f
			okU = true
		}
		if !okU {
			continue
		}
		if !okF {
			f = t - u
		}
		return t, u, f, true
	}
	return 0, 0, 0, false
}
