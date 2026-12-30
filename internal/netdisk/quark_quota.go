package netdisk

import (
	"context"
	"fmt"
)

// Quota 查询夸克网盘空间配额（只读）。
//
// ⚠ 端点与字段均为推断，**待 M-11 真机验证**：
// 复用既有探活端点 GET {Base}/member，从 data 里宽容匹配容量字段
// （total_capacity / total / capacity、use_capacity / used_capacity / used 等，见 quota_parse.go），
// 必要时再看一层嵌套对象（space / capacity / storage / member 等）。
// 字段全缺一律返回 error（由容量服务记 no_signal），绝不返回 0 冒充真实容量。
func (q *Quark) Quota(ctx context.Context, cookie string) (total, used int64, err error) {
	data, err := q.do(ctx, cookie, "GET", q.Base, "/member", nil, nil)
	if err != nil {
		return 0, 0, err
	}
	t, u, _, ok := parseQuotaFields(data)
	if !ok {
		return 0, 0, fmt.Errorf("netdisk: 夸克配额字段解析失败（字段为推断，待 M-11 真机验证）: %s", snippet(data))
	}
	return t, u, nil
}
