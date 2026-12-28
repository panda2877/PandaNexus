package transfer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
	taskID := "remote-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/offline/add_task_urls":
			_ = r.ParseForm()
			mu.Lock()
			urlCalls++
			mu.Unlock()
			if strings.TrimSpace(r.Form.Get("urls")) == "" {
				t.Errorf("urls 为空")
			}
			_, _ = w.Write([]byte(`{"state":true,"data":{"task_id":"` + taskID + `"}}`))
		case "/offline/get_list":
			mu.Lock()
			st := listState
			mu.Unlock()
			status := st
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{"tasks": []map[string]any{
					{"task_id": taskID, "name": "x", "status": status, "percent": 100},
				}},
			})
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

	// 刷新为 done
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

func TestSubmitOfflineTorrent(t *testing.T) {
	var gotSize int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/offline/add_task_torrent" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart 解析失败: %v", err)
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("缺少 file: %v", err)
		} else {
			b, _ := io.ReadAll(f)
			gotSize = len(b)
			f.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"data":{"task_id":"tor-1"}}`))
	}))
	defer srv.Close()
	netdisk.SetOfflineBaseURL(srv.URL)
	t.Cleanup(func() { netdisk.SetOfflineBaseURL("") })

	svc, _, _, ctx := newOfflineTestService(t)
	task, created, err := svc.SubmitOffline(ctx, "", "种子电影", "手动粘贴", "", []byte("d8:announce4:test"))
	if err != nil || !created {
		t.Fatalf("种子提交失败 created=%v err=%v", created, err)
	}
	if gotSize != 17 {
		t.Fatalf("种子内容长度不符: %d", gotSize)
	}
	if task.State != store.TransferTransferring || task.ShareURL != "" {
		t.Fatalf("任务不符: %+v", task)
	}
	// 相同种子幂等
	_, created2, err := svc.SubmitOffline(ctx, "", "另一个名字", "", "", []byte("d8:announce4:test"))
	if err != nil || created2 {
		t.Fatalf("相同种子应幂等 created=%v err=%v", created2, err)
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
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"error":"容量超限，空间不足"}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"data":{"task_id":"ok-2"}}`))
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
