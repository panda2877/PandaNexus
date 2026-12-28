package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/netdisk"
	"pandanexus/internal/store"
)

func newOfflineTestService(t *testing.T) (*Service, *store.Store, *CredStore, context.Context) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	kr, err := LoadOrCreateKeyring(filepath.Join(t.TempDir(), "keyring.json"))
	if err != nil {
		t.Fatal(err)
	}
	cred := NewCredStore(kr, st)
	if err := cred.SetCookie(ctx, "p115", "UID=1;CID=2;SEID=3;KID=4"); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, nil, nil, nil, cred, Config{})
	return svc, st, cred, ctx
}

func TestSubmitOfflineIdempotentAndRefresh(t *testing.T) {
	var mu sync.Mutex
	urlCalls := 0
	listState := 1
	taskID := "89e33e8eac2caf3272abd1f6ec0c483bcf63fdd3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/web/lixian/" {
			t.Errorf("unexpected path %s", r.URL.Path)
			return
		}
		switch r.URL.Query().Get("ac") {
		case "add_task_url":
			_ = r.ParseForm()
			mu.Lock()
			urlCalls++
			mu.Unlock()
			if strings.TrimSpace(r.Form.Get("url")) == "" {
				t.Errorf("url 为空")
			}
			_, _ = w.Write([]byte(`{"state":true,"errno":0,"errtype":"","errcode":0,"info_hash":"` + taskID + `"}`))
		case "task_lists":
			mu.Lock()
			st := listState
			mu.Unlock()
			tasks := []map[string]any{
				{"info_hash": taskID, "name": "x", "status": st, "percentDone": 100, "display_status": "finished"},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true, "errcode": 0, "page": 1, "page_count": 1, "tasks": tasks,
			})
		default:
			t.Errorf("unexpected ac %s", r.URL.Query().Get("ac"))
		}
	}))
	defer srv.Close()
	netdisk.SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() { netdisk.SetOfflineBaseURL("") })

	svc, st, _, ctx := newOfflineTestService(t)

	// base32 infohash（40 hex 对应的 base32）
	hexHash := "abcdef0123456789abcdef0123456789abcdef01"
	magnet1 := "magnet:?xt=urn:btih:" + hexHash + "&dn=电影A"
	task, created, err := svc.SubmitOffline(ctx, magnet1, "电影A", "源一", "", nil)
	if err != nil || !created {
		t.Fatalf("提交失败 created=%v err=%v", created, err)
	}
	if task.State != store.TransferTransferring || task.Kind != "offline" {
		t.Fatalf("任务状态/类型不符: %+v", task)
	}
	if !strings.HasPrefix(task.RawError, offlineRemoteKey) {
		t.Fatalf("远程任务 ID 未存档: %+v", task)
	}

	// 同一 infohash 大写/不同 dn 再次提交：幂等复用，不调用 115
	upper := strings.ToUpper(hexHash)
	task2, created2, err := svc.SubmitOffline(ctx, "magnet:?xt=urn:btih:"+upper, "别名", "源二", "", nil)
	if err != nil || created2 {
		t.Fatalf("幂等应复用 created=%v err=%v", created2, err)
	}
	if task2.ID != task.ID {
		t.Fatalf("幂等应返回同一任务 %d != %d", task2.ID, task.ID)
	}
	mu.Lock()
	calls := urlCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("幂等后不应重复请求 115，calls=%d", calls)
	}

	// 入库历史应为 running
	recs, err := st.ListLandingRecords(ctx, 10)
	if err != nil || len(recs) != 1 || recs[0].Landing != "offline" || recs[0].State != "running" ||
		recs[0].Source != "源一" || recs[0].PanType != "115" || recs[0].TaskID != task.ID {
		t.Fatalf("入库历史不符: %+v err=%v", recs, err)
	}

	// 刷新为 done（真实状态：status 2 = 完成）
	mu.Lock()
	listState = 2
	mu.Unlock()
	n, err := svc.RefreshOffline(ctx)
	if err != nil || n != 1 {
		t.Fatalf("刷新失败 n=%d err=%v", n, err)
	}
	got, err := st.GetTransferTask(ctx, task.ID)
	if err != nil || got.State != store.TransferDone {
		t.Fatalf("刷新后任务状态不符: %+v err=%v", got, err)
	}
	recs, _ = st.ListLandingRecords(ctx, 10)
	if recs[0].State != "done" {
		t.Fatalf("入库历史未更新为 done: %+v", recs[0])
	}
	ok, err := st.HasLandedURL(ctx, magnet1, "")
	if err != nil || !ok {
		t.Fatalf("done 后应在库 ok=%v err=%v", ok, err)
	}

	// done 后再次提交仍幂等
	_, created3, err := svc.SubmitOffline(ctx, magnet1, "", "", "", nil)
	if err != nil || created3 {
		t.Fatalf("done 后提交应幂等 created=%v err=%v", created3, err)
	}
}

func TestSubmitOfflineTorrentURLAndBytes(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web/lixian/" || r.URL.Query().Get("ac") != "add_task_url" {
			t.Errorf("unexpected %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = r.ParseForm()
		gotURL = r.Form.Get("url")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"info_hash":"tor-1"}`))
	}))
	defer srv.Close()
	netdisk.SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() { netdisk.SetOfflineBaseURL("") })

	svc, _, _, ctx := newOfflineTestService(t)
	// .torrent 直链可直接提交（2026-12 实测）
	torrentURL := "https://anibt.net/api/torrent/rel_test.torrent"
	task, created, err := svc.SubmitOffline(ctx, torrentURL, "种子电影", "手动粘贴", "", nil)
	if err != nil || !created {
		t.Fatalf("种子直链提交失败 created=%v err=%v", created, err)
	}
	if gotURL != torrentURL || task.State != store.TransferTransferring {
		t.Fatalf("提交内容/任务状态不符 url=%q task=%+v", gotURL, task)
	}
	// 相同种子直链幂等
	_, created2, err := svc.SubmitOffline(ctx, torrentURL, "另一个名字", "", "", nil)
	if err != nil || created2 {
		t.Fatalf("相同种子直链应幂等 created=%v err=%v", created2, err)
	}
	// 只有种子字节：115 网页版无上传接口，必须显式报错并落失败任务（不静默）
	task3, _, err := svc.SubmitOffline(ctx, "", "种子字节", "手动粘贴", "", []byte("d8:announce4:test"))
	if err == nil || !strings.Contains(err.Error(), ".torrent") {
		t.Fatalf("种子字节应明确报错，得到 %v", err)
	}
	if task3.State != store.TransferFailed || !strings.Contains(task3.FailureReason, ".torrent") {
		t.Fatalf("失败原因应可见: %+v", task3)
	}
	// 空链接且无种子
	if _, _, err := svc.SubmitOffline(ctx, " ", "", "", "", nil); err == nil {
		t.Fatal("空链接应报错")
	}
}

func TestSubmitOfflineFailureVisibleAndRetry(t *testing.T) {
	var mu sync.Mutex
	fail := true
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		calls++
		f := fail
		mu.Unlock()
		if f {
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"errcode":911,"error":"容量超限，空间不足"}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"info_hash":"ok-2"}`))
	}))
	defer srv.Close()
	netdisk.SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() { netdisk.SetOfflineBaseURL("") })

	svc, st, _, ctx := newOfflineTestService(t)
	magnet := "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01"
	task, _, err := svc.SubmitOffline(ctx, magnet, "失败片", "源", "", nil)
	if err == nil || !strings.Contains(err.Error(), "容量超限") {
		t.Fatalf("期望容量错误，得到 %v", err)
	}
	if task.State != store.TransferFailed || !strings.Contains(task.FailureReason, "容量超限") {
		t.Fatalf("失败原因未记入任务: %+v", task)
	}
	recs, _ := st.ListLandingRecords(ctx, 10)
	if len(recs) != 1 || recs[0].State != "failed" || !strings.Contains(recs[0].Reason, "容量超限") {
		t.Fatalf("失败未记入入库历史: %+v", recs)
	}
	// 失败后允许重新提交
	mu.Lock()
	fail = false
	mu.Unlock()
	task2, created2, err := svc.SubmitOffline(ctx, magnet, "失败片", "源", "", nil)
	if err != nil || !created2 || task2.ID != task.ID || task2.State != store.TransferTransferring {
		t.Fatalf("失败重试不符 task=%+v created=%v err=%v", task2, created2, err)
	}
	mu.Lock()
	if calls != 2 {
		t.Fatalf("重试应再次调用 115，calls=%d", calls)
	}
	mu.Unlock()
}

func TestSubmitOfflineMissingCookie(t *testing.T) {
	svc, _, _, ctx := newOfflineTestService(t)
	svc.cred = nil
	task, _, err := svc.SubmitOffline(ctx, "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01", "x", "", "", nil)
	if err == nil || !strings.Contains(err.Error(), "115") {
		t.Fatalf("缺少凭据应报错，得到 %v", err)
	}
	if task.State != store.TransferFailed || task.FailureReason == "" {
		t.Fatalf("失败原因应可见: %+v", task)
	}
}

func TestNormalizeMagnetInfoHash(t *testing.T) {
	hexHash := "abcdef0123456789abcdef0123456789abcdef01"
	if got := NormalizeMagnetInfoHash("magnet:?xt=urn:btih:" + strings.ToUpper(hexHash)); got != hexHash {
		t.Fatalf("hex 归一失败: %s", got)
	}
	// base32 32 位对应同一 hex
	b32 := "V645Q6JGO2D3T4HFFDMP24FPR3O5V4BZ"
	got := NormalizeMagnetInfoHash("magnet:?xt=urn%3Abtih%3A" + b32)
	if len(got) != 40 {
		t.Fatalf("base32 未转为 40 位 hex: %q", got)
	}
	if NormalizeMagnetInfoHash("https://pan.baidu.com/s/1") != "" {
		t.Fatal("非磁力应返回空")
	}
}

// 云离线目标目录 cid 来自配置（netdisk.p115_organize_cid → transfer.Config.P115OrganizeCID）。
func TestSubmitOfflineTargetPathIDFromConfig(t *testing.T) {
	var mu sync.Mutex
	var gotPathID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web/lixian/" || r.URL.Query().Get("ac") != "add_task_url" {
			t.Errorf("unexpected %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = r.ParseForm()
		mu.Lock()
		gotPathID = r.Form.Get("wp_path_id")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"info_hash":"h-dir"}`))
	}))
	defer srv.Close()
	netdisk.SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() { netdisk.SetOfflineBaseURL("") })

	svc, _, _, ctx := newOfflineTestService(t)
	svc.cfg.P115OrganizeCID = "987654321"

	if _, _, err := svc.SubmitOffline(ctx, "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01", "目录片", "源", "", nil); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	mu.Lock()
	got := gotPathID
	mu.Unlock()
	if got != "987654321" {
		t.Fatalf("wp_path_id 应来自配置，得到 %q", got)
	}

	// FromConfig 把 netdisk.p115_organize_cid 接入 transfer.Config；未配置保持 0
	cfg := FromConfig(config.Transfer{}, config.Netdisk{P115OrganizeCID: " 4242 "})
	if cfg.P115OrganizeCID != "4242" {
		t.Fatalf("FromConfig 未接入待整理目录 cid: %q", cfg.P115OrganizeCID)
	}
	if cfg := FromConfig(config.Transfer{}, config.Netdisk{}); cfg.P115OrganizeCID != "0" {
		t.Fatalf("未配置应回退 0，得到 %q", cfg.P115OrganizeCID)
	}
}
