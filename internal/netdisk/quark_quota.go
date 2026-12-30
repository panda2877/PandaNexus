package netdisk

import (
	"context"
	"fmt"
)

// Quota 查询夸克网盘空间配额（只读）。
//
// ✅ 2026-12-30 真机实测命中（xibei16g）：GET {Base}/member 的 data 里宽容匹配到
// total=6,597,069,766,656 / used=1,243,159,128,744 / free=5,353,910,637,912（≈6 TiB 总）。
// 仍保留宽容匹配（total_capacity / total / capacity、use_capacity / used_capacity / used 等，
// 见 quota_parse.go）以容忍字段改名或嵌套变化（必要时再看一层嵌套对象 space / capacity / storage / member）。
// 字段全缺一律返回 error（由容量服务记 no_signal），绝不返回 0 冒充真实容量。
func (q *Quark) Quota(ctx context.Context, cookie string) (total, used int64, err error) {
	data, err := q.do(ctx, cookie, "GET", q.Base, "/member", nil, nil)
	if err != nil {
		return 0, 0, err
	}
	t, u, _, ok := parseQuotaFields(data)
	if !ok {
		return 0, 0, fmt.Errorf("netdisk: 夸克配额字段解析失败（/member 响应里无 total+used 候选字段）: %s", snippet(data))
	}
	return t, u, nil
}
