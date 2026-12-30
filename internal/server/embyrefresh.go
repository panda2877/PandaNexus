// embyrefresh.go 刮削落盘后触发 Emby 库刷新（BR-4.2）。
//
// 背景：INV-1 要求关闭 Emby 侧刮削与实时监视器（Emby 不该碰网盘元数据）。
// 于是中枢写完 nfo/图片后，Emby 不会自己发现新元数据，必须显式触发一次库刷新，
// 否则「落地了但 Emby 里看不到」。
package server

import (
	"context"
	"log"
	"sync"
	"time"

	"pandanexus/internal/embyclient"
)

// embyRefreshHook 返回一个带最小间隔的 Emby 库刷新钩子：
// 刮削批量落盘时不必每个条目都刷一次（库扫描有成本），按 min_gap 节流。
func (s *Server) embyRefreshHook() func(ctx context.Context) error {
	gap := time.Duration(s.cfg.Metadata.EmbyRefreshMinGapSec) * time.Second
	if gap <= 0 {
		gap = 5 * time.Minute
	}
	var (
		mu   sync.Mutex
		last time.Time
	)
	return func(ctx context.Context) error {
		mu.Lock()
		if !last.IsZero() && time.Since(last) < gap {
			mu.Unlock()
			return nil
		}
		last = time.Now()
		mu.Unlock()
		base := s.cfg.Emby.BaseURL
		if base == "" {
			base = "http://127.0.0.1:8096"
		}
		if err := embyclient.New(base, s.cfg.Emby.APIKey).Refresh(ctx); err != nil {
			return err
		}
		log.Printf("metadata: 已触发 Emby 库刷新（新写入的 nfo/图片需 Emby 重扫后才可见）")
		return nil
	}
}
