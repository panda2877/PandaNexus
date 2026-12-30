// embyrefresh.go 刮削落盘后触发 Emby 库刷新（BR-4.2）。
//
// 背景：INV-1 要求关闭 Emby 侧刮削与实时监视器（Emby 不该碰网盘元数据）。
// 于是中枢写完 nfo/图片后，Emby 不会自己发现新元数据，必须显式触发一次库刷新，
// 否则「落地了但 Emby 里看不到」。
package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/embyclient"
)

// embyPrewarmItem 在入库后异步让 Emby 提前探一次（BR-5.8 方案 A）。
//
// 背景：Emby 4.10 不读 nfo 里的 <fileinfo>/<streamdetails>，只在首次取 PlaybackInfo
// 时沿 .strm 自己探一次（实测 ~3.4s，之后永久缓存为 ~15ms）。这里在扫库后主动
// 调一次 PlaybackInfo，把那一次探测从用户首次起播前移到入库后。
//
// 串行（embyPrewarmMu）：避免自动入库连续触发时并发探测 115（BR-R1）。
// 失败只记日志：预热是旁路动作，不影响已写入的 .strm 与条目状态。
func (s *Server) embyPrewarmItem(mediaItemID int64, strmRelPath string) {
	if !s.cfg.Emby.Prewarm || !s.cfg.Emby.LibraryRefresh {
		return
	}
	base := strings.TrimSpace(s.cfg.Emby.BaseURL)
	if base == "" || strings.TrimSpace(strmRelPath) == "" {
		return
	}
	p := embyclient.ItemPath(s.cfg.Emby.MediaMount, strmRelPath)
	go func() {
		s.embyPrewarmMu.Lock()
		defer s.embyPrewarmMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if err := embyclient.New(base, s.cfg.Emby.APIKey).PrewarmPath(ctx, p, embyclient.PrewarmOptions{}); err != nil {
			log.Printf("emby: 入库后预热探测失败（降级，不影响条目）: item=%d %v", mediaItemID, err)
			return
		}
		log.Printf("emby: 入库后预热探测完成（Emby 已缓存媒体信息）: item=%d", mediaItemID)
	}()
}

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
