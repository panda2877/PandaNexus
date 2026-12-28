package transfer

import "context"

// QuarkStub 是夸克适配器的占位实现（BR-2 §2：夸克只做中转，M-3 待实测回填）。
//
// 夸克在系统里只承担「收藏 / 中转」：分享转存到 /pandanexus-transfer，
// 再由 Downloader 分片下载转存到 115，批次结束即清理。
// 三个接口（转存 / 取直链 / 删除）均需实测后回填；未回填前调用一律返回
// FailNotImplemented，上层据此把任务标 failed 且不重试。
type QuarkStub struct {
	Cred *CredStore
}

// NewQuarkStub 构造夸克占位适配器（cookie 已由 CredStore 加密保管）。
func NewQuarkStub(cred *CredStore) *QuarkStub { return &QuarkStub{Cred: cred} }

func (q *QuarkStub) SaveShare(ctx context.Context, shareURL, dir string) ([]ShareFile, error) {
	return nil, NotImplemented("夸克分享转存接口（SaveShare）")
}

func (q *QuarkStub) DownloadURL(ctx context.Context, p string) (string, error) {
	return "", NotImplemented("夸克直链接口（DownloadURL）")
}

func (q *QuarkStub) Delete(ctx context.Context, p string) error {
	return NotImplemented("夸克删除接口（Delete）")
}

// 编译期确认满足契约。
var _ Quark = (*QuarkStub)(nil)
