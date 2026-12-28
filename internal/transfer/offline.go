package transfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"time"

	"pandanexus/internal/netdisk"
	"pandanexus/internal/store"
)

// offlineClient 是 115 云离线客户端契约（netdisk.P115 已实现，单测可替换）。
type offlineClient interface {
	OfflineAddURL(ctx context.Context, cookie, rawURL string) (string, error)
	OfflineAddTorrent(ctx context.Context, cookie string, torrent []byte, name string) (string, error)
	OfflineList(ctx context.Context, cookie string) ([]netdisk.OfflineTask, error)
}

// offlineClientFactory 构造 115 云离线客户端（测试可覆盖为 fake）。
var offlineClientFactory = func() offlineClient { return netdisk.NewP115() }

// offlineRemoteKey 是 115 远程任务 ID 在本地任务 raw_error 中的存档前缀。
// 现有 transfer_task 表没有远程任务 ID 列，且本次不改 transfer 表结构，因此复用 raw_error 存档原始上游信息。
const offlineRemoteKey = "115_task_id="

// offlineActiveStates 是「进行中或成功」的幂等复用状态集合。
func offlineReusableState(state string) bool {
	switch state {
	case store.TransferPending, store.TransferResolving, store.TransferTransferring,
		store.TransferVerifying, store.TransferDone:
		return true
	}
	return false
}

// NormalizeMagnetInfoHash 从磁力链接抽取 infohash 并归一为小写 hex（40 位）；
// 32 位 base32 自动转 40 位 hex。非磁力链接返回空串。
func NormalizeMagnetInfoHash(raw string) string {
	raw = strings.TrimSpace(raw)
	low := strings.ToLower(raw)
	if !strings.HasPrefix(low, "magnet:") {
		return ""
	}
	idx := strings.Index(raw, "?")
	if idx < 0 {
		return ""
	}
	q, err := url.ParseQuery(raw[idx+1:])
	if err != nil {
		return ""
	}
	for _, key := range []string{"xt", "xt.1"} {
		for _, v := range q[key] {
			lv := strings.ToLower(strings.TrimSpace(v))
			if strings.HasPrefix(lv, "urn:btih:") {
				return normalizeOfflineInfoHash(lv[len("urn:btih:"):])
			}
		}
	}
	return ""
}

// normalizeOfflineInfoHash 归一 infohash：40 位 hex 小写；32 位 base32 解码为 20 字节 hex；否则返回小写原文。
func normalizeOfflineInfoHash(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	// 去掉可能的 urn:btih: 前缀
	if i := strings.LastIndex(strings.ToLower(h), "urn:btih:"); i >= 0 {
		h = h[i+len("urn:btih:"):]
	}
	h = strings.TrimSpace(h)
	if len(h) == 40 {
		if b, err := hex.DecodeString(h); err == nil && len(b) == 20 {
			return strings.ToLower(h)
		}
	}
	if len(h) == 32 {
		if b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(h)); err == nil && len(b) == 20 {
			return hex.EncodeToString(b)
		}
	}
	return strings.ToLower(h)
}

// offlineIdemKey 生成离线任务幂等键：磁力按归一 infohash，种子按内容摘要，其余 URL 按归一链接。
func offlineIdemKey(rawURL string, torrent []byte) string {
	var basis string
	switch {
	case len(torrent) > 0:
		sum := sha256.Sum256(torrent)
		basis = "torrent:" + hex.EncodeToString(sum[:])
	default:
		if ih := NormalizeMagnetInfoHash(rawURL); ih != "" {
			basis = "magnet:" + ih
		} else {
			basis = "url:" + NormalizeShareURL(rawURL)
		}
	}
	sum := sha256.Sum256([]byte("offline|" + basis))
	return hex.EncodeToString(sum[:])
}

// SubmitOffline 提交磁力 / 种子到 115 云离线（kind=offline，幂等）。
// torrent 为空表示 rawURL 是磁力或 .torrent 直链。
// 幂等：同一 infohash / URL 已有进行中或成功任务时直接返回既有任务（created=false），不再请求 115。
func (s *Service) SubmitOffline(ctx context.Context, rawURL, title, source, extractCode string, torrent []byte) (store.TransferTask, bool, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" && len(torrent) == 0 {
		return store.TransferTask{}, false, errors.New("transfer: 离线链接为空")
	}
	if s.st == nil {
		return store.TransferTask{}, false, errors.New("transfer: 未初始化存储")
	}
	start := time.Now()
	title = strings.TrimSpace(title)
	if title == "" {
		title = defaultOfflineTitle(rawURL)
	}
	if strings.TrimSpace(source) == "" {
		source = "115离线"
	}

	idem := offlineIdemKey(rawURL, torrent)
	created := false
	var task store.TransferTask
	if existing, err := s.st.GetTransferTaskByIdem(ctx, idem); err == nil {
		if offlineReusableState(existing.State) {
			return existing, false, nil
		}
		// 失败任务允许重新提交：复用原行重置状态，不新建重复记录。
		existing.State = store.TransferPending
		existing.FailureReason = ""
		existing.RawError = ""
		existing.ElapsedMS = 0
		existing.Attempts = 0
		existing.ShareURL = rawURL
		if err := s.st.UpdateTransferTask(ctx, existing); err != nil {
			return store.TransferTask{}, false, err
		}
		task = existing
		created = true
	} else if errors.Is(err, sql.ErrNoRows) {
		t, ok, err := s.st.CreateTransferTaskIfAbsent(ctx, store.TransferTask{
			IdemKey:   idem,
			Kind:      "offline",
			State:     store.TransferPending,
			ShareURL:  rawURL,
			TargetDir: "/pandanexus-offline",
		})
		if err != nil {
			return store.TransferTask{}, false, err
		}
		if !ok && offlineReusableState(t.State) {
			return t, false, nil
		}
		task = t
		created = ok
	} else {
		return store.TransferTask{}, false, err
	}

	markFailure := func(reason string, rawErr error) (store.TransferTask, bool, error) {
		raw := reason
		if rawErr != nil {
			raw = rawErr.Error()
		}
		task.State = store.TransferFailed
		task.FailureReason = reason
		task.RawError = raw
		task.ElapsedMS = time.Since(start).Milliseconds()
		task.Attempts++
		if err := s.st.UpdateTransferTask(ctx, task); err != nil {
			return task, created, err
		}
		recordLanding(ctx, s.st, store.LandingRecord{
			Title: title, Source: source, PanType: "115", Landing: "offline",
			TaskID: task.ID, State: "failed", Reason: reason,
			RawURL: rawURL, InfoHash: NormalizeMagnetInfoHash(rawURL),
		})
		return task, created, rawErr
	}

	cookie, err := s.offlineCookie(ctx)
	if err != nil {
		return markFailure(err.Error(), err)
	}

	client := offlineClientFactory()
	// 把配置的 115 待整理目录 cid 注入客户端（wp_path_id），未实现该方法的 fake 保持默认。
	if setter, ok := client.(interface{ SetOfflinePathID(string) }); ok {
		setter.SetOfflinePathID(s.cfg.P115OrganizeCID)
	}
	var remoteID string
	if len(torrent) > 0 {
		name := title
		remoteID, err = client.OfflineAddTorrent(ctx, cookie, torrent, name)
	} else {
		remoteID, err = client.OfflineAddURL(ctx, cookie, rawURL)
	}
	if err != nil {
		reason := err.Error()
		if !strings.HasPrefix(reason, "115 云离线失败") {
			reason = "115 云离线失败：" + reason
		}
		return markFailure(reason, err)
	}

	task.State = store.TransferTransferring
	task.FailureReason = ""
	task.RawError = offlineRemoteKey + remoteID
	task.ElapsedMS = time.Since(start).Milliseconds()
	task.Attempts++
	if err := s.st.UpdateTransferTask(ctx, task); err != nil {
		return task, created, err
	}
	recordLanding(ctx, s.st, store.LandingRecord{
		Title: title, Source: source, PanType: "115", Landing: "offline",
		TaskID: task.ID, State: "running", Reason: "",
		RawURL: rawURL, InfoHash: NormalizeMagnetInfoHash(rawURL),
	})
	return task, created, nil
}

func (s *Service) offlineCookie(ctx context.Context) (string, error) {
	if s.cred == nil {
		return "", errors.New("115 云离线失败：未配置 115 账号凭据（Cookie）")
	}
	cookie, err := s.cred.GetCookie(ctx, "p115")
	if err != nil || strings.TrimSpace(cookie) == "" {
		return "", errors.New("115 云离线失败：未配置 115 Cookie 或登录已失效，请先绑定 115 账号")
	}
	return cookie, nil
}

func defaultOfflineTitle(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "115云离线任务"
	}
	if strings.HasPrefix(strings.ToLower(rawURL), "magnet:") {
		if i := strings.Index(rawURL, "?"); i >= 0 {
			if q, err := url.ParseQuery(rawURL[i+1:]); err == nil {
				if dn := strings.TrimSpace(q.Get("dn")); dn != "" {
					return dn
				}
			}
		}
		return "115云离线任务"
	}
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		base := u.Path[strings.LastIndex(u.Path, "/")+1:]
		if base != "" {
			return base
		}
	}
	return "115云离线任务"
}

// recordLanding 写入入库历史（失败不阻断主流程，返回错误仅记录在任务里时使用）。
func recordLanding(ctx context.Context, st *store.Store, r store.LandingRecord) {
	if st == nil {
		return
	}
	if r.At == "" {
		r.At = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, _ = st.InsertLandingRecord(ctx, r)
}

func remoteTaskID(t store.TransferTask) string {
	if strings.HasPrefix(t.RawError, offlineRemoteKey) {
		return strings.TrimSpace(strings.TrimPrefix(t.RawError, offlineRemoteKey))
	}
	return ""
}

// RefreshOffline 拉取 115 云离线任务列表并刷新本地离线任务状态（pending → running → done/failed）。
// 返回被更新的任务数。
func (s *Service) RefreshOffline(ctx context.Context) (int, error) {
	if s.st == nil {
		return 0, errors.New("transfer: 未初始化存储")
	}
	tasks, err := s.st.ListTransferTasksByState(ctx,
		store.TransferPending, store.TransferResolving, store.TransferTransferring, store.TransferVerifying)
	if err != nil {
		return 0, err
	}
	offlineTasks := make([]store.TransferTask, 0, len(tasks))
	for _, t := range tasks {
		if t.Kind == "offline" {
			offlineTasks = append(offlineTasks, t)
		}
	}
	if len(offlineTasks) == 0 {
		return 0, nil
	}
	cookie, err := s.offlineCookie(ctx)
	if err != nil {
		return 0, err
	}
	remote, err := offlineClientFactory().OfflineList(ctx, cookie)
	if err != nil {
		return 0, err
	}
	byID := make(map[string]netdisk.OfflineTask, len(remote))
	for _, rt := range remote {
		if rt.TaskID != "" {
			byID[rt.TaskID] = rt
		}
	}
	updated := 0
	for _, t := range offlineTasks {
		id := remoteTaskID(t)
		if id == "" {
			continue
		}
		rt, ok := byID[id]
		if !ok {
			continue
		}
		prev := t.State
		switch rt.State {
		case "done":
			t.State = store.TransferDone
			t.FailureReason = ""
			_ = s.st.UpdateLandingRecordState(ctx, t.ID, "done", "")
		case "failed":
			reason := strings.TrimSpace(rt.Err)
			if reason == "" {
				reason = "115 云离线下载失败"
			}
			if !strings.HasPrefix(reason, "115 云离线失败") {
				reason = "115 云离线失败：" + reason
			}
			t.State = store.TransferFailed
			t.FailureReason = reason
			_ = s.st.UpdateLandingRecordState(ctx, t.ID, "failed", reason)
		case "running":
			t.State = store.TransferTransferring
			_ = s.st.UpdateLandingRecordState(ctx, t.ID, "running", "")
		default: // pending
			if t.State != store.TransferPending {
				t.State = store.TransferPending
			}
			_ = s.st.UpdateLandingRecordState(ctx, t.ID, "running", "")
		}
		if t.State != prev {
			if err := s.st.UpdateTransferTask(ctx, t); err != nil {
				return updated, err
			}
			updated++
		}
	}
	return updated, nil
}
