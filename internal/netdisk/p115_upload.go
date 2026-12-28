package netdisk

import (
	"context"
	"errors"
)

// UploadFile 上传一个小文件到指定目录（待上传 API 规格确认后实现）。
func (p *P115) UploadFile(ctx context.Context, cookie, pid, name string, data []byte) error {
	return errors.New("netdisk: 115 上传接口尚未实现")
}
