package embyclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeLibraryEmby 起一个假 Emby 媒体库服务：记录请求并按内存状态返回库列表。
type fakeLibraryEmby struct {
	srv     *httptest.Server
	mu      sync.Mutex
	libs    []VirtualFolder
	gets    int
	posts   int
	lastReq CreateLibraryRequest
	lastTok string
	lastCT  string
	lastQS  string
}

func newFakeLibraryEmby(t *testing.T, libs ...VirtualFolder) *fakeLibraryEmby {
	t.Helper()
	f := &fakeLibraryEmby{libs: libs}
	mux := http.NewServeMux()
	mux.HandleFunc("/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lastTok = r.Header.Get("X-Emby-Token")
		f.lastQS = r.URL.RawQuery
		switch r.Method {
		case http.MethodGet:
			f.gets++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(f.libs)
		case http.MethodPost:
			f.posts++
			f.lastCT = r.Header.Get("Content-Type")
			var req CreateLibraryRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("bad body: " + err.Error()))
				return
			}
			f.lastReq = req
			f.libs = append(f.libs, VirtualFolder{
				Name:           req.Name,
				CollectionType: req.CollectionType,
				Locations:      req.Paths,
				LibraryOptions: req.LibraryOptions,
			})
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.srv = srv
	return f
}

func movieLib() VirtualFolder {
	return VirtualFolder{
		Name:           "电影",
		CollectionType: "movies",
		Locations:      []string{"/media/电影"},
		LibraryOptions: map[string]any{
			"EnableRealtimeMonitor": true,
			"SaveLocalMetadata":     false,
			"MetadataSavers":        []any{"nfo"},
			"TypeOptions": []any{
				map[string]any{
					"Type":                 "Movie",
					"MetadataFetchers":     []any{"tmdb"},
					"ImageFetchers":        []any{"tmdb"},
					"MetadataFetcherOrder": []any{"tmdb"},
				},
			},
		},
	}
}

func TestListLibraries_SendsGetWithToken(t *testing.T) {
	f := newFakeLibraryEmby(t, movieLib())
	c := New(f.srv.URL+"/", "0123456789abcdef0123456789abcdef")
	libs, err := c.ListLibraries(context.Background())
	if err != nil {
		t.Fatalf("ListLibraries: %v", err)
	}
	if len(libs) != 1 || libs[0].Name != "电影" || libs[0].CollectionType != "movies" {
		t.Fatalf("库列表解析不对: %+v", libs)
	}
	if f.lastTok != "0123456789abcdef0123456789abcdef" {
		t.Errorf("X-Emby-Token 头未带上: %q", f.lastTok)
	}
	if f.lastQS != "" {
		t.Errorf("密钥不应出现在 query 参数: %q", f.lastQS)
	}
	if f.gets != 1 || f.posts != 0 {
		t.Errorf("应只发一次 GET，实际 gets=%d posts=%d", f.gets, f.posts)
	}
}

func TestListLibraries_Non2xxScrubsKey(t *testing.T) {
	const key = "SECRETEMBYKEY0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Access token is invalid: " + key))
	}))
	defer srv.Close()
	_, err := New(srv.URL, key).ListLibraries(context.Background())
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("错误应带状态码: %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("错误泄漏了 API Key: %v", err)
	}
}

func TestListLibraries_EmptyBaseURL(t *testing.T) {
	_, err := New("", "key").ListLibraries(context.Background())
	if err == nil || !strings.Contains(err.Error(), "emby.base_url") {
		t.Fatalf("空 base_url 应报错指明配置项，实际 %v", err)
	}
}

func TestCreateLibrary_SendsBodyNotQuery(t *testing.T) {
	f := newFakeLibraryEmby(t)
	c := New(f.srv.URL, "tok")
	req := CreateLibraryRequest{
		Name:           "电视剧",
		CollectionType: "tvshows",
		RefreshLibrary: true,
		Paths:          []string{"/media/电视剧"},
		LibraryOptions: SanitizeLibraryOptions(nil),
	}
	if err := c.CreateLibrary(context.Background(), req); err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	if f.posts != 1 {
		t.Fatalf("应发一次 POST，实际 %d", f.posts)
	}
	if f.lastQS != "" {
		t.Errorf("建库参数应走 request body，不应放 query: %q", f.lastQS)
	}
	if !strings.HasPrefix(f.lastCT, "application/json") {
		t.Errorf("Content-Type 应为 application/json，实际 %q", f.lastCT)
	}
	if f.lastTok != "tok" {
		t.Errorf("X-Emby-Token 未带: %q", f.lastTok)
	}
	if f.lastReq.Name != "电视剧" || f.lastReq.CollectionType != "tvshows" {
		t.Errorf("body 字段不对: %+v", f.lastReq)
	}
	if len(f.lastReq.Paths) != 1 || f.lastReq.Paths[0] != "/media/电视剧" {
		t.Errorf("body Paths 不对: %+v", f.lastReq.Paths)
	}
}

func TestCreateLibrary_ValidationAndErrors(t *testing.T) {
	c := New("http://127.0.0.1:1", "key")
	if err := c.CreateLibrary(context.Background(), CreateLibraryRequest{CollectionType: "movies", Paths: []string{"/media/电影"}}); err == nil {
		t.Error("缺 Name 应报错")
	}
	if err := c.CreateLibrary(context.Background(), CreateLibraryRequest{Name: "电影", Paths: []string{"/media/电影"}}); err == nil {
		t.Error("缺 CollectionType 应报错")
	}
	if err := c.CreateLibrary(context.Background(), CreateLibraryRequest{Name: "电影", CollectionType: "movies"}); err == nil {
		t.Error("缺 Paths 应报错")
	}
	if err := c.CreateLibrary(context.Background(), CreateLibraryRequest{Name: "电影", CollectionType: "movies", Paths: []string{"/media/电影"}}); err == nil {
		t.Error("连不上应报错")
	}
}

func TestEnsureLibraries_CreatesMissingAndIsIdempotent(t *testing.T) {
	f := newFakeLibraryEmby(t, movieLib())
	c := New(f.srv.URL, "tok")
	specs := DefaultLibrarySpecs("")

	// 第一轮：电影已存在 → existing；电视剧缺失 → created。
	res, err := EnsureLibraries(context.Background(), c, specs, EnsureOptions{})
	if err != nil {
		t.Fatalf("EnsureLibraries 第一轮: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("应返回 2 条结果，实际 %+v", res)
	}
	if res[0].Action != EnsureExisting || res[1].Action != EnsureCreated {
		t.Errorf("第一轮动作不对: %+v", res)
	}
	if f.posts != 1 {
		t.Fatalf("第一轮应只建 1 个库，实际 POST %d", f.posts)
	}
	if f.lastReq.CollectionType != "tvshows" || len(f.lastReq.Paths) != 1 || f.lastReq.Paths[0] != "/media/电视剧" {
		t.Errorf("新建电视剧库 body 不对: %+v", f.lastReq)
	}
	if !f.lastReq.RefreshLibrary {
		t.Errorf("新建库应带 RefreshLibrary=true: %+v", f.lastReq)
	}

	// 新库的 LibraryOptions 必须清空刮削/实时监视（INV-1）。
	opts := f.lastReq.LibraryOptions
	if opts["EnableRealtimeMonitor"] != false {
		t.Errorf("EnableRealtimeMonitor 应为 false: %v", opts["EnableRealtimeMonitor"])
	}
	if list, ok := opts["MetadataSavers"].([]any); !ok || len(list) != 0 {
		t.Errorf("MetadataSavers 应清空: %v", opts["MetadataSavers"])
	}
	types, ok := opts["TypeOptions"].([]any)
	if !ok || len(types) != 1 {
		t.Fatalf("TypeOptions 应保留 1 个类型条目: %v", opts["TypeOptions"])
	}
	tm, _ := types[0].(map[string]any)
	for _, k := range []string{"MetadataFetchers", "ImageFetchers", "MetadataFetcherOrder", "ImageFetcherOrder"} {
		if l, ok := tm[k].([]any); !ok || len(l) != 0 {
			t.Errorf("TypeOptions[%s] 应清空: %v", k, tm[k])
		}
	}

	// 第二轮：两个库都在 → 全 existing，不再 POST（幂等）。
	res2, err := EnsureLibraries(context.Background(), c, specs, EnsureOptions{})
	if err != nil {
		t.Fatalf("EnsureLibraries 第二轮: %v", err)
	}
	for _, r := range res2 {
		if r.Action != EnsureExisting {
			t.Errorf("重复执行应全部 existing: %+v", res2)
		}
	}
	if f.posts != 1 {
		t.Errorf("重复执行不应再 POST，实际 POST %d", f.posts)
	}
}

func TestEnsureLibraries_DryRunNoWrite(t *testing.T) {
	f := newFakeLibraryEmby(t)
	c := New(f.srv.URL, "tok")
	res, err := EnsureLibraries(context.Background(), c, DefaultLibrarySpecs("/mnt/media"), EnsureOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("应返回 2 条结果: %+v", res)
	}
	for _, r := range res {
		if r.Action != EnsureSkipped {
			t.Errorf("dry-run 应全部 skipped: %+v", res)
		}
	}
	if f.posts != 0 {
		t.Errorf("dry-run 不应 POST，实际 %d", f.posts)
	}
	if res[0].Location != "/mnt/media/电影" || res[1].Location != "/mnt/media/电视剧" {
		t.Errorf("media_mount 未生效: %+v", res)
	}
}

func TestEnsureLibraries_MismatchErrorsWithoutWrite(t *testing.T) {
	// 同名但类型错（历史上 query 参数被忽略会建出 movies 库）。
	f := newFakeLibraryEmby(t, VirtualFolder{
		Name: "电视剧", CollectionType: "movies", Locations: []string{"/media/电视剧"},
	})
	c := New(f.srv.URL, "tok")
	_, err := EnsureLibraries(context.Background(), c, DefaultLibrarySpecs(""), EnsureOptions{})
	if err == nil {
		t.Fatal("同名不同类型应报错")
	}
	if !strings.Contains(err.Error(), "CollectionType") {
		t.Errorf("错误应说明类型不一致: %v", err)
	}
	if f.posts != 0 {
		t.Errorf("冲突时不应建库，实际 POST %d", f.posts)
	}

	// 同名同类型但路径错。
	f2 := newFakeLibraryEmby(t, VirtualFolder{
		Name: "电影", CollectionType: "movies", Locations: []string{"/media/old"},
	})
	_, err = EnsureLibraries(context.Background(), New(f2.srv.URL, "tok"), DefaultLibrarySpecs(""), EnsureOptions{})
	if err == nil || !strings.Contains(err.Error(), "Locations") {
		t.Fatalf("路径不一致应报错，实际 %v", err)
	}
	if f2.posts != 0 {
		t.Errorf("路径冲突时不应建库，实际 POST %d", f2.posts)
	}
}

func TestSanitizeLibraryOptions_NilDefaults(t *testing.T) {
	opts := SanitizeLibraryOptions(nil)
	if opts["EnableRealtimeMonitor"] != false || opts["SaveLocalMetadata"] != false {
		t.Errorf("默认选项应为安全值: %+v", opts)
	}
	if list, ok := opts["TypeOptions"].([]any); !ok || len(list) != 0 {
		t.Errorf("默认 TypeOptions 应为空: %v", opts["TypeOptions"])
	}
	if list, ok := opts["DisabledLocalMetadataReaders"].([]any); !ok || len(list) != 0 {
		t.Errorf("默认应开启本地元数据读取: %v", opts["DisabledLocalMetadataReaders"])
	}
}
