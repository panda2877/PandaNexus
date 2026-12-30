package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

const (
	testFileID = "f-1001"
	testTitle  = "星际穿越"
	urlV1      = "https://cdn.example.invalid/p115/v1?t=1&sign=aaa"
	urlV2      = "https://cdn.example.invalid/p115/v2?t=2&sign=bbb"
)

type testEnv struct {
	st   *store.Store
	svc  *Service
	fake *linkprovider.FakeProvider
	now  time.Time
	root string
	item int64
	rel  string
}

// newEnv 建库 + 一条已刮削条目 + 假取链器；时钟可随 env.now 推进。
func newEnv(t *testing.T, policy RenewPolicy, itemState string) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "lib.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rel, err := strm.MovieRelPath("科幻", testTitle, 2014, 0, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{st: st, root: t.TempDir(), rel: rel, now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	env.fake = linkprovider.NewFake(linkprovider.FakeScript{URL: urlV1, ExpireAt: env.now.Add(15 * time.Minute)})
	svc, err := NewService(st, env.fake, Config{
		Root:        env.root,
		RenewPolicy: policy,
		RenewSkew:   10 * time.Minute,
		Now:         func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	env.svc = svc
	id, err := st.InsertMediaItem(ctx, store.MediaItem{
		Kind: "movie", Title: testTitle, Year: 2014,
		P115FileID: testFileID, P115Path: "/电影/科幻/x.mkv",
		StrmRelPath: rel, Category: "科幻", State: itemState,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.item = id
	return env
}

func (e *testEnv) strmPath() string {
	return filepath.Join(e.root, filepath.FromSlash(e.rel))
}

func (e *testEnv) readStrm(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(e.strmPath())
	if err != nil {
		t.Fatalf("读取 .strm 失败: %v", err)
	}
	return string(b)
}

// index 把条目从 已刮削 入库（必要时从 待识别 逐级推进到 已刮削）。
func (e *testEnv) index(t *testing.T, taskID int64) IndexResult {
	t.Helper()
	ctx := context.Background()
	m, err := e.st.GetMediaItem(ctx, e.item)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{StateIdentified, StateOrganized, StateScraped} {
		if m.State == StateScraped {
			break
		}
		if err := e.svc.Advance(ctx, e.item, to); err != nil {
			t.Fatal(err)
		}
		m.State = to
	}
	res, err := e.svc.Index(ctx, e.item, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCanTransition(t *testing.T) {
	cases := []struct {
		from, to string
		ok       bool
	}{
		{StatePendingIdentify, StateIdentified, true},
		{StateIdentified, StateOrganized, true},
		{StateOrganized, StateScraped, true},
		{StateScraped, StateIndexed, true},
		{StateIndexed, StateDegraded, true},
		{StateIndexed, StateInvalid, true},
		// 非法：跳级 / 回退 / 已入库回中间态 / 终态再迁移 / 同态
		{StatePendingIdentify, StateOrganized, false},
		{StatePendingIdentify, StateIndexed, false},
		{StateIdentified, StatePendingIdentify, false},
		{StateIndexed, StateScraped, false},
		{StateIndexed, StateOrganized, false},
		{StateDegraded, StateIndexed, false},
		{StateDegraded, StateIdentified, false},
		{StateInvalid, StateIndexed, false},
		{StateIndexed, StateIndexed, false},
		{StateIndexed, "不存在", false},
	}
	for _, tc := range cases {
		err := CanTransition(tc.from, tc.to)
		if tc.ok && err != nil {
			t.Errorf("应允许 %s → %s, got %v", tc.from, tc.to, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("应拒绝 %s → %s", tc.from, tc.to)
		}
	}
}

func TestAdvancePersistsAndRejectsRollback(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	res := env.index(t, 1)
	if res.State != StateIndexed {
		t.Fatalf("入库后状态=%q want=%q", res.State, StateIndexed)
	}
	m, err := env.st.GetMediaItem(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != StateIndexed {
		t.Fatalf("落库状态=%q", m.State)
	}
	// 已入库不允许回退到中间态
	for _, to := range []string{StateIdentified, StateOrganized, StateScraped} {
		if err := env.svc.Advance(ctx, env.item, to); err == nil {
			t.Fatalf("已入库 → %s 应被拒绝", to)
		}
	}
	m2, _ := env.st.GetMediaItem(ctx, env.item)
	if m2.State != StateIndexed {
		t.Fatalf("非法回退不应改状态，got %q", m2.State)
	}
	// 已入库 → 降级 允许
	if err := env.svc.Advance(ctx, env.item, StateDegraded); err != nil {
		t.Fatal(err)
	}
	// 降级 → 已入库 不允许
	if err := env.svc.Advance(ctx, env.item, StateIndexed); err == nil {
		t.Fatal("降级 → 已入库 应被拒绝")
	}
}

func TestRenewExpireScheduledAndIdempotent(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 7)
	if got := env.readStrm(t); got != urlV1+"\n" {
		t.Fatalf(".strm=%q", got)
	}

	// 未到续期窗口：skipped 且不调用取链
	env.now = env.now.Add(time.Minute) // 到期前 10m 窗口边界前
	res, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionSkipped {
		t.Fatalf("未到续期点应 skipped, got %s", res.Action)
	}
	if env.fake.Calls(testFileID) != 1 {
		t.Fatalf("未到续期点不应重取, calls=%d", env.fake.Calls(testFileID))
	}

	// 进入续期窗口 + URL 不变：幂等跳过（不重写文件）
	env.now = env.now.Add(5 * time.Minute) // 距过期 9m
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV1, ExpireAt: env.now.Add(15 * time.Minute)})
	res, err = env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionUnchanged || res.Written {
		t.Fatalf("URL 不变应 unchanged/written=false, got %+v", res)
	}
	if env.readStrm(t) != urlV1+"\n" {
		t.Fatal(".strm 不应变化")
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.RenewedAt != "" {
		t.Fatalf("URL 不变不应记 renewed_at, got %q", l.RenewedAt)
	}

	// 进入续期窗口 + URL 变化：覆盖 .strm 并记 renewed_at
	env.now = env.now.Add(6 * time.Minute)
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	res, err = env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionRewritten || !res.Written {
		t.Fatalf("URL 变化应 rewritten/written=true, got %+v", res)
	}
	if env.readStrm(t) != urlV2+"\n" {
		t.Fatalf(".strm 未覆盖: %q", env.readStrm(t))
	}
	l, _ = env.st.GetStrmLink(ctx, env.item)
	if l.RenewedAt == "" || l.URLHash != strm.URLHash(urlV2) {
		t.Fatalf("应记 renewed_at 与新 hash: %+v", l)
	}
}

func TestRenewNoExpireAndOnInvalidBranch(t *testing.T) {
	// 分支一：expire 策略但直链无 expire → 不按时间续期（只在失效时重取）
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV1}) // ExpireAt 零值
	env.index(t, 1)
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.ExpiresAt != "" {
		t.Fatalf("无 expire 时 expires_at 应留空, got %q", l.ExpiresAt)
	}
	env.now = env.now.Add(24 * time.Hour)
	before := env.fake.Calls(testFileID)
	res, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionSkipped || env.fake.Calls(testFileID) != before {
		t.Fatalf("无 expire 不应定时续期: %+v calls=%d", res, env.fake.Calls(testFileID))
	}

	// 分支二：on_invalid 策略，即使有 expire 也不按时间续期
	env2 := newEnv(t, RenewOnInvalid, StatePendingIdentify)
	env2.index(t, 1)
	env2.now = env2.now.Add(time.Hour)
	before2 := env2.fake.Calls(testFileID)
	res2, err := env2.svc.Renew(ctx, env2.item)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Action != ActionSkipped || env2.fake.Calls(testFileID) != before2 {
		t.Fatalf("on_invalid 策略不应定时续期: %+v calls=%d", res2, env2.fake.Calls(testFileID))
	}
	// 失效时重取（Refresh）：URL 变化 → 覆盖 .strm
	env2.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2})
	res3, err := env2.svc.Refresh(ctx, env2.item)
	if err != nil {
		t.Fatal(err)
	}
	if res3.Action != ActionRewritten || env2.readStrm(t) != urlV2+"\n" {
		t.Fatalf("on_invalid 失效时重取应改写: %+v", res3)
	}
}

func TestFailureClassificationDoesNotChangeState(t *testing.T) {
	cases := []struct {
		name     string
		script   linkprovider.FakeScript
		wantKind string
	}{
		{"401 link_invalid", linkprovider.FakeScript{Status: 401}, strm.FailureLinkInvalid},
		{"403 link_invalid", linkprovider.FakeScript{Status: 403}, strm.FailureLinkInvalid},
		{"404 resource_deleted", linkprovider.FakeScript{Status: 404}, strm.FailureResourceDeleted},
		{"410 resource_deleted", linkprovider.FakeScript{Status: 410}, strm.FailureResourceDeleted},
		{"500 unknown", linkprovider.FakeScript{Status: 500}, strm.FailureUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, RenewExpire, StatePendingIdentify)
			ctx := context.Background()
			env.index(t, 1)
			env.fake.SetFile(testFileID, tc.script)

			// 只分类并记录：不改 media_item.state，.strm 保留
			_, _, err := env.fake.Fetch(ctx, testFileID)
			if err == nil {
				t.Fatal("应返回错误")
			}
			kind, recErr := env.svc.RecordFailure(ctx, env.item, err)
			if recErr != nil {
				t.Fatal(recErr)
			}
			if kind != tc.wantKind {
				t.Fatalf("kind=%q want=%q", kind, tc.wantKind)
			}
			m, _ := env.st.GetMediaItem(ctx, env.item)
			if m.State != StateIndexed {
				t.Fatalf("记录失败分类不得改条目状态, got %q", m.State)
			}
			l, _ := env.st.GetStrmLink(ctx, env.item)
			if l.FailureKind != tc.wantKind || l.CheckResult != tc.wantKind {
				t.Fatalf("strm_link 应记录失败种类: %+v", l)
			}
			if env.readStrm(t) != urlV1+"\n" {
				t.Fatal(".strm 应保留不动")
			}
		})
	}
}

func TestRefreshFailureTransitionsAndKeepsStrm(t *testing.T) {
	cases := []struct {
		name      string
		script    linkprovider.FakeScript
		wantState string
		wantKind  string
		wantAct   string
	}{
		{"403 降级", linkprovider.FakeScript{Status: 403}, StateDegraded, strm.FailureLinkInvalid, ActionDegraded},
		{"404 失效", linkprovider.FakeScript{Status: 404}, StateInvalid, strm.FailureResourceDeleted, ActionInvalidated},
		{"500 保持已入库", linkprovider.FakeScript{Status: 500}, StateIndexed, strm.FailureUnknown, ActionFailedUnknown},
		{"超时 保持已入库", linkprovider.FakeScript{Timeout: 5 * time.Millisecond}, StateIndexed, strm.FailureUnknown, ActionFailedUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, RenewOnInvalid, StatePendingIdentify)
			ctx := context.Background()
			env.index(t, 1)
			env.fake.SetFile(testFileID, tc.script)
			res, err := env.svc.Refresh(ctx, env.item)
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != tc.wantAct || res.State != tc.wantState || res.FailureKind != tc.wantKind {
				t.Fatalf("got %+v want action=%s state=%s kind=%s", res, tc.wantAct, tc.wantState, tc.wantKind)
			}
			m, _ := env.st.GetMediaItem(ctx, env.item)
			if m.State != tc.wantState {
				t.Fatalf("落库条目状态=%q want=%q (%+v)", m.State, tc.wantState, m)
			}
			l, _ := env.st.GetStrmLink(ctx, env.item)
			if l.FailureKind != tc.wantKind {
				t.Fatalf("strm_link 失败种类=%q want=%q", l.FailureKind, tc.wantKind)
			}
			if tc.wantState != StateIndexed && m.FailureKind != tc.wantKind {
				t.Fatalf("降级/失效应记 failure_kind=%q, got %q", tc.wantKind, m.FailureKind)
			}
			// 不自动删 .strm
			if env.readStrm(t) != urlV1+"\n" {
				t.Fatal(".strm 应保留")
			}
		})
	}
}

func TestIndexFailureDoesNotAdvanceState(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.fake.SetFile(testFileID, linkprovider.FakeScript{Status: 403})
	// 推到 已刮削
	for _, to := range []string{StateIdentified, StateOrganized, StateScraped} {
		if err := env.svc.Advance(ctx, env.item, to); err != nil {
			t.Fatal(err)
		}
	}
	res, err := env.svc.Index(ctx, env.item, 5)
	if err == nil {
		t.Fatal("取链失败 Index 应报错")
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateScraped {
		t.Fatalf("取链失败不得推进状态, got %q", m.State)
	}
	if _, statErr := os.Stat(env.strmPath()); !os.IsNotExist(statErr) {
		t.Fatalf("取链失败不得写 .strm (err=%v)", statErr)
	}
	task, err := env.st.GetLibraryIndexTaskByIdem(ctx, store.IndexTaskIdemKey(env.item, 5))
	if err != nil {
		t.Fatal(err)
	}
	if task.State != "failed" || task.Error == "" {
		t.Fatalf("任务应落 failed: %+v", task)
	}
	_ = res
}

func TestIndexIdemTaskAndRenewResult(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	first := env.index(t, 42)
	if !first.TaskCreated || first.IdemKey != store.IndexTaskIdemKey(env.item, 42) {
		t.Fatalf("首次入库结果不符: %+v", first)
	}
	second, err := env.svc.Index(ctx, env.item, 42)
	if err != nil {
		t.Fatal(err)
	}
	if second.TaskCreated || second.TaskID != first.TaskID || second.Written || second.URLChanged {
		t.Fatalf("重复触发应幂等更新同一行: %+v", second)
	}
	rows, err := env.st.CountLibraryIndexTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("重复触发不应新增行, rows=%d", rows)
	}
}

func TestDegradeUnknownRejected(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)
	if err := env.svc.Degrade(ctx, env.item, strm.FailureUnknown); err == nil {
		t.Fatal("unknown 不应触发状态迁移")
	}
	if err := env.svc.Degrade(ctx, env.item, strm.FailureLinkInvalid); err != nil {
		t.Fatal(err)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateDegraded || m.FailureKind != strm.FailureLinkInvalid {
		t.Fatalf("应转降级并记 link_invalid: %+v", m)
	}
}

func TestParseRenewPolicy(t *testing.T) {
	cases := map[string]struct {
		want RenewPolicy
		ok   bool
	}{
		"":           {RenewExpire, true},
		"expire":     {RenewExpire, true},
		"on_invalid": {RenewOnInvalid, true},
		"other":      {"", false},
	}
	for in, tc := range cases {
		got, err := ParseRenewPolicy(in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("ParseRenewPolicy(%q)=%q,%v want %q", in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("ParseRenewPolicy(%q) 应报错", in)
		}
	}
}

func TestRenewDueTable(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		policy RenewPolicy
		exp    time.Time
		want   bool
	}{
		{"expire 未到期", RenewExpire, now.Add(20 * time.Minute), false},
		{"expire 进入窗口", RenewExpire, now.Add(5 * time.Minute), true},
		{"expire 已过期", RenewExpire, now.Add(-time.Minute), true},
		{"expire 无 expire", RenewExpire, time.Time{}, false},
		{"on_invalid 即使到期", RenewOnInvalid, now.Add(-time.Minute), false},
	}
	for _, tc := range cases {
		if got := RenewDue(tc.policy, tc.exp, now, 10*time.Minute); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestNewServiceValidation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := linkprovider.NewFake(linkprovider.FakeScript{URL: urlV1})
	if _, err := NewService(nil, p, Config{}); err == nil {
		t.Fatal("store 为空应报错")
	}
	if _, err := NewService(st, nil, Config{}); err == nil {
		t.Fatal("provider 为空应报错")
	}
	if _, err := NewService(st, p, Config{RenewPolicy: "bogus"}); err == nil {
		t.Fatal("非法策略应报错")
	}
	svc, err := NewService(st, p, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Advance(context.Background(), 9999, StateIdentified); !errors.Is(err, err) || err == nil {
		t.Fatal("条目不存在应报错")
	}
}

// TestCanRecover：只有 降级(link_invalid) → 已入库 允许恢复（BR-5 W-6）。
func TestCanRecover(t *testing.T) {
	cases := []struct {
		from, to, kind string
		ok             bool
	}{
		{StateDegraded, StateIndexed, strm.FailureLinkInvalid, true},
		{StateDegraded, StateIndexed, strm.FailureResourceDeleted, false},
		{StateDegraded, StateIndexed, strm.FailureUnknown, false},
		{StateDegraded, StateIndexed, "", false},
		{StateInvalid, StateIndexed, strm.FailureLinkInvalid, false},
		{StateIndexed, StateIndexed, strm.FailureLinkInvalid, false},
		{StateDegraded, StateScraped, strm.FailureLinkInvalid, false},
		{StateDegraded, StateDegraded, strm.FailureLinkInvalid, false},
	}
	for _, tc := range cases {
		err := CanRecover(tc.from, tc.to, tc.kind)
		if tc.ok && err != nil {
			t.Errorf("应允许恢复 %s → %s（%s）, got %v", tc.from, tc.to, tc.kind, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("应拒绝恢复 %s → %s（%s）", tc.from, tc.to, tc.kind)
		}
	}
}

// TestRefreshRecoversDegradedItem：降级(link_invalid)条目续签成功 → 自动回到 已入库。
func TestRefreshRecoversDegradedItem(t *testing.T) {
	env := newEnv(t, RenewOnInvalid, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)

	// 先制造降级：取链 403（link_invalid）
	env.fake.SetFile(testFileID, linkprovider.FakeScript{Status: 403})
	res, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDegraded || res.FailureKind != strm.FailureLinkInvalid {
		t.Fatalf("应降级并记 link_invalid: %+v", res)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateDegraded || m.FailureKind != strm.FailureLinkInvalid {
		t.Fatalf("落库状态应为降级并记 link_invalid: %+v", m)
	}

	// 续签成功 → 自动恢复到 已入库
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	res2, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != StateIndexed {
		t.Fatalf("续签成功后应恢复已入库: %+v", res2)
	}
	m2, _ := env.st.GetMediaItem(ctx, env.item)
	if m2.State != StateIndexed {
		t.Fatalf("落库状态应回到已入库, got %q", m2.State)
	}
	if m2.FailureKind != "" {
		t.Fatalf("恢复后 failure_kind 应清空, got %q", m2.FailureKind)
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.CheckResult != "ok" || l.FailureKind != "" {
		t.Fatalf("strm_link 应记 ok 且清空失败种类: %+v", l)
	}
	if env.readStrm(t) != urlV2+"\n" {
		t.Fatalf(".strm 应被改写: %q", env.readStrm(t))
	}
}

// TestRenewRecoversDegradedItem：定时续期分支续签成功同样恢复降级条目。
func TestRenewRecoversDegradedItem(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)
	if err := env.svc.Degrade(ctx, env.item, strm.FailureLinkInvalid); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(6 * time.Minute) // 进入续期窗口
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	res, err := env.svc.Renew(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionRewritten {
		t.Fatalf("应续签改写: %+v", res)
	}
	if res.State != StateIndexed {
		t.Fatalf("续期成功后应恢复已入库: %+v", res)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateIndexed || m.FailureKind != "" {
		t.Fatalf("恢复后应已入库且无失败种类: %+v", m)
	}
}

// TestInvalidItemNotRevived：失效(resource_deleted)是终态，续签成功也不复活。
func TestInvalidItemNotRevived(t *testing.T) {
	env := newEnv(t, RenewOnInvalid, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)

	// 404 → 失效
	env.fake.SetFile(testFileID, linkprovider.FakeScript{Status: 404})
	res, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateInvalid {
		t.Fatalf("404 应转失效: %+v", res)
	}

	// 续签成功也不得复活
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	res2, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != StateInvalid {
		t.Fatalf("失效条目不得复活: %+v", res2)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateInvalid || m.FailureKind != strm.FailureResourceDeleted {
		t.Fatalf("失效条目状态与失败种类应不变: %+v", m)
	}
}

// TestCanIndex：Index 入口状态判定（BR-5 §16 #6）。
func TestCanIndex(t *testing.T) {
	cases := []struct {
		from, kind string
		ok         bool
	}{
		{StateScraped, "", true},
		{StateIndexed, "", true},
		{StateDegraded, strm.FailureLinkInvalid, true},
		{StateDegraded, strm.FailureResourceDeleted, false},
		{StateDegraded, strm.FailureUnknown, false},
		{StateDegraded, "", false},
		{StateInvalid, strm.FailureResourceDeleted, false},
		{StateInvalid, strm.FailureLinkInvalid, false},
		{StatePendingIdentify, "", false},
		{StateOrganized, "", false},
		{StateIdentified, "", false},
		{"不存在", "", false},
	}
	for _, tc := range cases {
		err := CanIndex(tc.from, tc.kind)
		if tc.ok && err != nil {
			t.Errorf("应允许 Index %s(%s) → 已入库, got %v", tc.from, tc.kind, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("应拒绝 Index %s(%s) → 已入库", tc.from, tc.kind)
		}
	}
}

// TestIndexReindexesDegradedItem：降级(link_invalid)条目可直接重新入库。
func TestIndexReindexesDegradedItem(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)

	// 制造降级：403 → link_invalid
	env.fake.SetFile(testFileID, linkprovider.FakeScript{Status: 403})
	res, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateDegraded {
		t.Fatalf("应转降级: %+v", res)
	}
	// 篡改 .strm 确认重新入库确实重写
	if err := os.WriteFile(env.strmPath(), []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 取链恢复成功 → 直接 Index 重新入库
	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	idx, err := env.svc.Index(ctx, env.item, 2)
	if err != nil {
		t.Fatalf("降级条目应允许直接重新入库: %v", err)
	}
	if idx.State != StateIndexed || !idx.Written || !idx.URLChanged {
		t.Fatalf("重新入库结果不符: %+v", idx)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateIndexed || m.FailureKind != "" {
		t.Fatalf("重新入库后应为已入库且清空 failure_kind: %+v", m)
	}
	l, _ := env.st.GetStrmLink(ctx, env.item)
	if l.CheckResult != "ok" || l.FailureKind != "" || l.URLHash != strm.URLHash(urlV2) {
		t.Fatalf("strm_link 应为 ok 且清空失败种类: %+v", l)
	}
	if env.readStrm(t) != urlV2+"\n" {
		t.Fatalf(".strm 应被重写: %q", env.readStrm(t))
	}

	// 已入库重复 Index 仍幂等（unchanged / 不重写）
	again, err := env.svc.Index(ctx, env.item, 2)
	if err != nil {
		t.Fatal(err)
	}
	if again.Written || again.URLChanged || again.State != StateIndexed {
		t.Fatalf("重复 Index 应幂等: %+v", again)
	}
	m2, _ := env.st.GetMediaItem(ctx, env.item)
	if m2.State != StateIndexed || m2.FailureKind != "" {
		t.Fatalf("幂等后状态应不变: %+v", m2)
	}
}

// TestIndexRejectsInvalidItem：失效(resource_deleted)是终态，Index 直接拒绝且不复活/不写盘。
func TestIndexRejectsInvalidItem(t *testing.T) {
	env := newEnv(t, RenewExpire, StatePendingIdentify)
	ctx := context.Background()
	env.index(t, 1)

	env.fake.SetFile(testFileID, linkprovider.FakeScript{Status: 404})
	res, err := env.svc.Refresh(ctx, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != StateInvalid {
		t.Fatalf("404 应转失效: %+v", res)
	}
	if err := os.WriteFile(env.strmPath(), []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tasksBefore, _ := env.st.CountLibraryIndexTasks(ctx)

	env.fake.SetFile(testFileID, linkprovider.FakeScript{URL: urlV2, ExpireAt: env.now.Add(15 * time.Minute)})
	if _, err := env.svc.Index(ctx, env.item, 3); err == nil {
		t.Fatal("失效条目 Index 应被拒绝")
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if m.State != StateInvalid || m.FailureKind != strm.FailureResourceDeleted {
		t.Fatalf("失效条目不得复活: %+v", m)
	}
	if env.readStrm(t) != "stale\n" {
		t.Fatalf("拒绝时不得改写 .strm: %q", env.readStrm(t))
	}
	tasksAfter, _ := env.st.CountLibraryIndexTasks(ctx)
	if tasksAfter != tasksBefore {
		t.Fatalf("拒绝时不应新建入库任务: before=%d after=%d", tasksBefore, tasksAfter)
	}
	// 失效后降级也不得通过 Index 重新入库
	if _, err := env.svc.Index(ctx, env.item, 4); err == nil {
		t.Fatal("失效条目重复 Index 仍应被拒绝")
	}
}
