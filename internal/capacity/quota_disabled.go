package capacity

import (
	"context"
	"errors"
)

// disabledQuotaProvider 是「无信号源」桩适配器：不发起任何网络请求，恒返回 error，
// 由容量服务把结果落为 no_signal（BR-7.12，不显示 0）。
// 用于 capacity.quota_probe=false（默认）：115 / 夸克的配额端点与字段均为推断、
// 未经 M-11 真机实测，风控优先（BR-R1）不在生产环境发起未知请求。
type disabledQuotaProvider struct{ reason string }

// Quota 恒返回 error（no_signal）。
func (d disabledQuotaProvider) Quota(context.Context) (int64, int64, error) {
	r := d.reason
	if r == "" {
		r = "配额探测未启用（capacity.quota_probe=false）"
	}
	return 0, 0, errors.New(r)
}

// DisabledQuota 返回一个恒为「无信号源」的配额适配器（不发网络请求）。
// reason 会作为快照的 detail 展示（说明为何没有数据）。
func DisabledQuota(reason string) QuotaProvider { return disabledQuotaProvider{reason: reason} }
