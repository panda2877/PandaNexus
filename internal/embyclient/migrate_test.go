package embyclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// progressFixture 是假 Emby 的条目夹具。
type progressFixture struct {
	Id       string
	Name     string
	Type     string
	UserData map[string]any
}

// newProgressFakeEmby 起一个假 Emby，按用户返回夹具，并支持 StartIndex/Limit 分页。
// 记录所有收到请求的路径与 query，验证 token 头。
func newProgressFakeEmby(t *testing.T, key string, users []map[string]any, itemsByUser map[string][]progressFixture, pageSize int) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if got := r.Header.Get("X-Emby-Token"); got != key {
			t.Errorf("%s 缺 X-Emby-Token: %q", r.URL.Path, got)
		}
		if r.Method != http.MethodGet {
			t.Errorf("ExtractProgress 只应发 GET，实际 %s %s", r.Method, r.URL.Path)
		}
		switch {
		case r.URL.Path == "/Users":
			_ = json.NewEncoder(w).Encode(users)
		case strings.HasPrefix(r.URL.Path, "/Users/") && strings.HasSuffix(r.URL.Path, "/Items"):
			uid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Users/"), "/Items")
			// 验证关键查询参数。
			q := r.URL.Query()
			if q.Get("Recursive") != "true" || q.Get("IncludeItemTypes") != "Movie,Episode" || q.Get("Fields") != "UserData" {
				t.Errorf("条目查询参数不符: %s", r.URL.RawQuery)
			}
			all := itemsByUser[uid]
			start := 0
			if s := q.Get("StartIndex"); s != "" {
				_, _ = fmt.Sscanf(s, "%d", &start)
			}
			limit := pageSize
			if l := q.Get("Limit"); l != "" {
				var parsed int
				_, _ = fmt.Sscanf(l, "%d", &parsed)
				if parsed > 0 && parsed < limit {
					limit = parsed
				}
			}
			end := start + limit
			if start > len(all) {
				start = len(all)
			}
			if end > len(all) {
				end = len(all)
			}
			page := make([]map[string]any, 0, end-start)
			for _, f := range all[start:end] {
				page = append(page, map[string]any{
					"Id":       f.Id,
					"Name":     f.Name,
					"Type":     f.Type,
					"UserData": f.UserData,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            page,
				"TotalRecordCount": len(all),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "unexpected "+r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func TestExtractProgress_PathsPaginationAndParsing(t *testing.T) {
	const key = "progress-test-key"
	users := []map[string]any{
		{"Id": "u-2", "Name": "bob"},
		{"Id": "u-1", "Name": "alice"},
	}
	items := map[string][]progressFixture{
		"u-1": {
			{Id: "item-b", Name: "影片B", Type: "Movie", UserData: map[string]any{
				"Played": true, "PlaybackPositionTicks": int64(0), "IsFavorite": true,
				"LastPlayedDate": "2026-12-30T08:00:00Z",
			}},
			{Id: "item-a", Name: "影片A", Type: "Movie", UserData: map[string]any{
				"Played": false, "PlaybackPositionTicks": int64(123456789), "IsFavorite": false,
				"LastPlayedDate": "2026-12-29T01:02:03Z",
			}},
			{Id: "item-c", Name: "剧集C", Type: "Episode", UserData: map[string]any{
				"Played": false, "PlaybackPositionTicks": int64(42), "IsFavorite": false,
			}},
		},
		"u-2": {
			{Id: "item-a", Name: "影片A", Type: "Movie", UserData: map[string]any{
				"Played": true, "PlaybackPositionTicks": int64(0), "IsFavorite": false,
			}},
		},
	}
	srv, paths := newProgressFakeEmby(t, key, users, items, 1) // 每页 1 条，强制分页
	c := New(srv.URL, key)
	got, err := c.ExtractProgress(context.Background())
	if err != nil {
		t.Fatalf("ExtractProgress: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("应得到 4 条指纹，实际 %d: %+v", len(got), got)
	}
	// 稳定排序 (UserID, ItemID): u-1/item-a, u-1/item-b, u-1/item-c, u-2/item-a
	wantOrder := []string{"u-1/item-a", "u-1/item-b", "u-1/item-c", "u-2/item-a"}
	for i, w := range wantOrder {
		if got[i].UserID+"/"+got[i].ItemID != w {
			t.Errorf("第 %d 条排序应为 %s，实际 %s/%s", i, w, got[i].UserID, got[i].ItemID)
		}
	}
	byKey := map[string]ProgressFingerprint{}
	for _, f := range got {
		byKey[f.UserID+"/"+f.ItemID] = f
	}
	a := byKey["u-1/item-a"]
	if a.UserName != "alice" || a.ItemName != "影片A" || a.ItemType != "Movie" ||
		a.Played || a.PositionTicks != 123456789 || a.IsFavorite ||
		a.LastPlayedDate != "2026-12-29T01:02:03Z" {
		t.Errorf("字段解析不符: %+v", a)
	}
	b := byKey["u-1/item-b"]
	if !b.Played || !b.IsFavorite || b.PositionTicks != 0 || b.LastPlayedDate != "2026-12-30T08:00:00Z" {
		t.Errorf("item-b 字段解析不符: %+v", b)
	}
	// 验证请求：GET /Users + 每个用户分页（u-1 三页、u-2 一页）。
	var usersReq, itemReqs int
	for _, p := range *paths {
		if strings.HasPrefix(p, "/Users?") || p == "/Users?" {
			usersReq++
		}
		if strings.Contains(p, "/Items?") {
			itemReqs++
			if strings.Contains(p, "StartIndex=0") && strings.Contains(p, "Limit=500") {
				// 第一页参数正常
			}
		}
	}
	if usersReq != 1 {
		t.Errorf("应请求 GET /Users 一次，实际 %d", usersReq)
	}
	if itemReqs != 4 {
		t.Errorf("应共请求条目 4 次（分页），实际 %d: %v", itemReqs, *paths)
	}
}

// TestExtractProgress_EmptyUsers：/Users 为空数组 → 空结果、无错误、不请求条目。
func TestExtractProgress_EmptyUsers(t *testing.T) {
	srv, paths := newProgressFakeEmby(t, "k", []map[string]any{}, nil, 10)
	c := New(srv.URL, "k")
	got, err := c.ExtractProgress(context.Background())
	if err != nil {
		t.Fatalf("空用户不应报错: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空用户应返回空切片，实际 %+v", got)
	}
	for _, p := range *paths {
		if strings.Contains(p, "/Items") {
			t.Errorf("空用户不应请求条目: %s", p)
		}
	}
}

// TestExtractProgress_ArrayResponseTolerated：条目响应为裸数组时也容错解析。
func TestExtractProgress_ArrayResponseTolerated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_, _ = io.WriteString(w, `[{"Id":"u-1","Name":"alice"}]`)
		case "/Users/u-1/Items":
			_, _ = io.WriteString(w, `[{"Id":"i-1","Name":"A","Type":"Movie","UserData":{"Played":true,"PlaybackPositionTicks":0,"IsFavorite":false}}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	got, err := New(srv.URL, "k").ExtractProgress(context.Background())
	if err != nil {
		t.Fatalf("ExtractProgress: %v", err)
	}
	if len(got) != 1 || got[0].ItemID != "i-1" || !got[0].Played {
		t.Errorf("数组响应解析不符: %+v", got)
	}
}

// TestExtractProgress_ErrorScrubsKey：非 2xx 错误带状态码且不泄漏 API Key。
func TestExtractProgress_ErrorScrubsKey(t *testing.T) {
	const key = "SECRETPROGRESSKEY0123456789abcd"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users" {
			_, _ = io.WriteString(w, `[{"Id":"u-1","Name":"alice"}]`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "invalid token="+key)
	}))
	defer srv.Close()
	_, err := New(srv.URL, key).ExtractProgress(context.Background())
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("错误应带状态码: %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("错误泄漏 API Key: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("响应体里的密钥应被打码: %v", err)
	}
}

func TestExtractProgress_EmptyBaseURL(t *testing.T) {
	_, err := New("", "k").ExtractProgress(context.Background())
	if err == nil || !strings.Contains(err.Error(), "emby.base_url") {
		t.Errorf("空 BaseURL 应报未配置 emby.base_url，实际 %v", err)
	}
}

func sampleProgress() []ProgressFingerprint {
	return []ProgressFingerprint{
		{UserID: "u-1", UserName: "alice", ItemID: "b", ItemName: "B", ItemType: "Movie", Played: true, PositionTicks: 100, IsFavorite: false, LastPlayedDate: "2026-01-02"},
		{UserID: "u-1", UserName: "alice", ItemID: "a", ItemName: "A", ItemType: "Movie", Played: false, PositionTicks: 50, IsFavorite: true, LastPlayedDate: "2026-01-01"},
		{UserID: "u-2", UserName: "bob", ItemID: "a", ItemName: "A", ItemType: "Episode", Played: true, PositionTicks: 0, IsFavorite: false},
	}
}

func TestProgressDigest_OrderIndependentAndSensitive(t *testing.T) {
	a := sampleProgress()
	b := []ProgressFingerprint{a[2], a[0], a[1]}
	if ProgressDigest(a) != ProgressDigest(b) {
		t.Errorf("顺序不同摘要应一致: %s vs %s", ProgressDigest(a), ProgressDigest(b))
	}
	if ProgressDigest(nil) != ProgressDigest([]ProgressFingerprint{}) {
		t.Errorf("nil 与空切片摘要应一致")
	}
	base := ProgressDigest(a)
	mutations := []struct {
		name string
		mut  func([]ProgressFingerprint)
	}{
		{"played", func(x []ProgressFingerprint) { x[0].Played = !x[0].Played }},
		{"position", func(x []ProgressFingerprint) { x[0].PositionTicks++ }},
		{"favorite", func(x []ProgressFingerprint) { x[0].IsFavorite = !x[0].IsFavorite }},
		{"name", func(x []ProgressFingerprint) { x[0].ItemName = "改名" }},
		{"user", func(x []ProgressFingerprint) { x[0].UserID = "u-9" }},
		{"item", func(x []ProgressFingerprint) { x[0].ItemID = "z" }},
	}
	for _, m := range mutations {
		cp := append([]ProgressFingerprint(nil), a...)
		m.mut(cp)
		if ProgressDigest(cp) == base {
			t.Errorf("%s 变化后摘要应改变", m.name)
		}
	}
}

func TestDiffProgress_MissingChangedExtra(t *testing.T) {
	before := []ProgressFingerprint{
		{UserID: "u-1", ItemID: "gone", ItemName: "消失", Played: true, PositionTicks: 10, IsFavorite: false},
		{UserID: "u-1", ItemID: "same", ItemName: "不变", Played: true, PositionTicks: 20, IsFavorite: true},
		{UserID: "u-1", ItemID: "chg", ItemName: "变化", Played: true, PositionTicks: 100, IsFavorite: true},
	}
	after := []ProgressFingerprint{
		{UserID: "u-1", ItemID: "same", ItemName: "不变", Played: true, PositionTicks: 20, IsFavorite: true},
		{UserID: "u-1", ItemID: "chg", ItemName: "变化", Played: false, PositionTicks: 200, IsFavorite: false},
		{UserID: "u-1", ItemID: "new", ItemName: "新增", Played: false, PositionTicks: 0, IsFavorite: false},
	}
	missing, changed, extra := DiffProgress(before, after)
	if len(missing) != 1 || missing[0].ItemID != "gone" || missing[0].Field != DiffFieldMissing {
		t.Errorf("missing 不符: %+v", missing)
	}
	if len(extra) != 1 || extra[0].ItemID != "new" || extra[0].Field != DiffFieldExtra {
		t.Errorf("extra 不符: %+v", extra)
	}
	if len(changed) != 3 {
		t.Fatalf("chg 应有 3 条字段级差异（Played/PositionTicks/IsFavorite），实际 %+v", changed)
	}
	gotFields := map[string]ProgressDiff{}
	for _, d := range changed {
		gotFields[d.Field] = d
	}
	if d := gotFields[DiffFieldPlayed]; d.Before != "true" || d.After != "false" || d.ItemID != "chg" {
		t.Errorf("Played 差异不符: %+v", d)
	}
	if d := gotFields[DiffFieldPositionTicks]; d.Before != "100" || d.After != "200" {
		t.Errorf("PositionTicks 差异不符: %+v", d)
	}
	if d := gotFields[DiffFieldIsFavorite]; d.Before != "true" || d.After != "false" {
		t.Errorf("IsFavorite 差异不符: %+v", d)
	}

	// 完全一致时无差异。
	m2, c2, e2 := DiffProgress(before, before)
	if len(m2)+len(c2)+len(e2) != 0 {
		t.Errorf("相同输入不应有差异: %+v %+v %+v", m2, c2, e2)
	}
}

func TestRetentionRate(t *testing.T) {
	before := sampleProgress()
	if rate := RetentionRate(before, before); rate != 1 {
		t.Errorf("完全一致保留率应为 1，实际 %v", rate)
	}
	if rate := RetentionRate(nil, before); rate != 1 {
		t.Errorf("before 为空保留率应为 1，实际 %v", rate)
	}
	// 3 条里 2 条完全一致，1 条进度变化 → 2/3。
	after := append([]ProgressFingerprint(nil), before...)
	after[0].PositionTicks += 1
	rate := RetentionRate(before, after)
	if diff := rate - 2.0/3.0; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("部分保留率应约 0.6667，实际 %v", rate)
	}
	// 全部丢失 → 0。
	if rate := RetentionRate(before, nil); rate != 0 {
		t.Errorf("全部丢失保留率应为 0，实际 %v", rate)
	}
	rep := BuildRetentionReport(before, after)
	if rep.BeforeCount != 3 || rep.AfterCount != 3 || rep.Matched != 2 || len(rep.Changed) != 1 || rep.Rate != rate {
		t.Errorf("汇总报告不符: %+v", rep)
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestConfigDirDigest_ExcludesAndStability(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "system.xml"), "config-a")
	writeFile(t, filepath.Join(root, "data", "library.db"), "db-bytes")
	writeFile(t, filepath.Join(root, "cache", "temporary.txt"), "cache-should-be-skipped")
	writeFile(t, filepath.Join(root, "logs", "emby.log"), "log-skipped")
	writeFile(t, filepath.Join(root, "transcodes", "tmp.ts"), "transcode-skipped")
	writeFile(t, filepath.Join(root, "metadata", "movie.nfo"), "metadata-hashed")

	s1, err := ConfigDirDigest(root)
	if err != nil {
		t.Fatalf("ConfigDirDigest: %v", err)
	}
	if _, ok := s1.Files["system.xml"]; !ok {
		t.Errorf("缺少 system.xml: %v", s1.Files)
	}
	if _, ok := s1.Files["data/library.db"]; !ok {
		t.Errorf("缺少 data/library.db: %v", s1.Files)
	}
	if _, ok := s1.Files["metadata/movie.nfo"]; !ok {
		t.Errorf("默认应逐文件摘要 metadata: %v", s1.Files)
	}
	for p := range s1.Files {
		if strings.HasPrefix(p, "cache/") || strings.HasPrefix(p, "logs/") || strings.HasPrefix(p, "transcodes/") {
			t.Errorf("排除目录不应进 Files: %s", p)
		}
	}
	skippedSet := map[string]bool{}
	for _, s := range s1.Skipped {
		skippedSet[s] = true
	}
	for _, want := range []string{"cache", "logs", "transcodes"} {
		if !skippedSet[want] {
			t.Errorf("Skipped 应记录 %s，实际 %v", want, s1.Skipped)
		}
	}
	if s1.TotalBytes != int64(len("config-a")+len("db-bytes")+len("metadata-hashed")) {
		t.Errorf("TotalBytes 不符: %d", s1.TotalBytes)
	}
	if len(s1.TreeDigest) != 64 {
		t.Errorf("TreeDigest 应为 sha256 hex: %q", s1.TreeDigest)
	}

	// 易变目录内容变化不影响摘要。
	writeFile(t, filepath.Join(root, "cache", "temporary.txt"), "changed-cache")
	writeFile(t, filepath.Join(root, "log", "other.log"), "root log skipped")
	s2, err := ConfigDirDigest(root)
	if err != nil {
		t.Fatalf("ConfigDirDigest again: %v", err)
	}
	if s2.TreeDigest != s1.TreeDigest || len(s2.Files) != len(s1.Files) {
		t.Errorf("cache 变化不应改变摘要: %s vs %s", s1.TreeDigest, s2.TreeDigest)
	}
	foundLog := false
	for _, s := range s2.Skipped {
		if s == "log" {
			foundLog = true
		}
	}
	if !foundLog {
		t.Errorf("新增排除目录 log 应进 Skipped: %v", s2.Skipped)
	}

	// 内容变化 → 摘要变化。
	writeFile(t, filepath.Join(root, "system.xml"), "config-b")
	s3, err := ConfigDirDigest(root)
	if err != nil {
		t.Fatalf("ConfigDirDigest s3: %v", err)
	}
	if s3.TreeDigest == s1.TreeDigest {
		t.Errorf("文件内容变化摘要应改变")
	}
	if s3.Files["system.xml"] == s1.Files["system.xml"] {
		t.Errorf("system.xml 哈希应变化")
	}

	// 改名 → 摘要变化。
	if err := os.Rename(filepath.Join(root, "system.xml"), filepath.Join(root, "system2.xml")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	s4, err := ConfigDirDigest(root)
	if err != nil {
		t.Fatalf("ConfigDirDigest s4: %v", err)
	}
	if s4.TreeDigest == s3.TreeDigest {
		t.Errorf("文件改名摘要应改变")
	}
}

func TestConfigDirDigest_OptionsAndErrors(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, "metadata", "x.nfo"), "x")

	// 显式排除 metadata：应进 Skipped 且不进 Files。
	sum, err := ConfigDirDigestWithOptions(root, ConfigDirOptions{ExcludeDirs: []string{"metadata"}})
	if err != nil {
		t.Fatalf("ConfigDirDigestWithOptions: %v", err)
	}
	if _, ok := sum.Files["metadata/x.nfo"]; ok {
		t.Errorf("metadata 应被排除")
	}
	if len(sum.Skipped) != 1 || sum.Skipped[0] != "metadata" {
		t.Errorf("Skipped 应含 metadata: %v", sum.Skipped)
	}

	if _, err := ConfigDirDigest(filepath.Join(root, "no-such-dir")); err == nil {
		t.Errorf("不存在目录应报错")
	}
	if _, err := ConfigDirDigest(""); err == nil {
		t.Errorf("空目录参数应报错")
	}
	if _, err := ConfigDirDigest(filepath.Join(root, "a.txt")); err == nil {
		t.Errorf("文件路径（非目录）应报错")
	}
	empty := t.TempDir()
	if _, err := ConfigDirDigest(empty); err == nil || !strings.Contains(err.Error(), "没有可摘要的文件") {
		t.Errorf("空目录应返回明确错误，实际 %v", err)
	}
	if os.Geteuid() != 0 {
		ro := t.TempDir()
		writeFile(t, filepath.Join(ro, "secret.txt"), "x")
		target := filepath.Join(ro, "secret.txt")
		if err := os.Chmod(target, 0o000); err == nil {
			defer os.Chmod(target, 0o600)
			if _, err := ConfigDirDigest(ro); err == nil {
				t.Errorf("权限错误应返回错误")
			}
		}
	}
}
