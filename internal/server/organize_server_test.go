package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pandanexus/internal/config"
	"pandanexus/internal/organize"
	"pandanexus/internal/store"
)

// fakeOrganizeSearcher 是可切换候选的假 TMDB 检索器（不连外网）。
type fakeOrganizeSearcher struct {
	mu    sync.Mutex
	cands []organize.Candidate
	calls []string
}

func (f *fakeOrganizeSearcher) Search(_ context.Context, query string, _ int, _ string) ([]organize.Candidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, query)
	out := make([]organize.Candidate, len(f.cands))
	copy(out, f.cands)
	return out, nil
}

func (f *fakeOrganizeSearcher) set(cands ...organize.Candidate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cands = append([]organize.Candidate(nil), cands...)
}

func newOrganizeTestServer(t *testing.T, searcher organize.Searcher) (*Server, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	root := filepath.Join(dir, "media")
	if err := os.MkdirAll(filepath.Join(root, "待整理"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Data.Dir = dir
	cfg.Media.Root = root
	cfg.Search.Sources = nil
	cfg.TMDB.APIKey = ""
	cfg.Organize.InboxDir = "待整理"
	srv := New(cfg, st, "test")
	srv.organize = organize.NewService(st, searcher, nil, organize.Config{
		Root: root, InboxDir: "待整理", Rules: organize.DefaultRules(),
	})
	return srv, st, root
}

func writeInboxFile(t *testing.T, root, name string) {
	t.Helper()
	p := filepath.Join(root, "待整理", name)
	if err := os.WriteFile(p, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v body=%s", err, rec.Body.String())
	}
	return out
}

func TestOrganizeAuthRequired(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	srv, _, _ := newOrganizeTestServer(t, searcher)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/organize/overview", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 API 应 401，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/organize", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("未登录页面应 303 → /login，实际 %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// POST 端点同样被拒
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/organize/scan", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 scan 应 401，实际 %d", rec.Code)
	}
}

func TestOrganizeScanAndOverview(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	searcher.set(organize.Candidate{
		TMDBID: 157336, Kind: "movie", Title: "星际穿越", Year: 2014,
		Language: "en", Country: "US", Genres: []string{"科幻", "剧情"},
	})
	srv, _, root := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	writeInboxFile(t, root, "星际穿越.2014.1080p.mkv")

	rec := do(http.MethodPost, "/api/v1/organize/scan", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("scan code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON[struct {
		Results []organizeResultJSON `json:"results"`
	}](t, rec)
	if len(resp.Results) != 1 || resp.Results[0].State != organize.StateDone {
		t.Fatalf("scan results=%+v", resp.Results)
	}
	if !strings.HasPrefix(resp.Results[0].TargetPath, "电影/外语电影/星际穿越 (2014) {tmdbid=157336}/") {
		t.Fatalf("目标路径不符: %q", resp.Results[0].TargetPath)
	}
	targetAbs := filepath.Join(root, filepath.FromSlash(resp.Results[0].TargetPath))
	if _, err := os.Stat(targetAbs); err != nil {
		t.Fatalf("目标文件不存在 %s: %v", targetAbs, err)
	}
	if _, err := os.Stat(filepath.Join(root, "待整理", "星际穿越.2014.1080p.mkv")); !os.IsNotExist(err) {
		t.Fatalf("源文件应已移走")
	}

	rec = do(http.MethodGet, "/api/v1/organize/overview", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d body=%s", rec.Code, rec.Body.String())
	}
	ov := decodeJSON[organize.Overview](t, rec)
	if ov.OrganizedCount != 1 || ov.PendingCount != 0 || ov.UnmatchedCount != 0 {
		t.Fatalf("overview 计数不符: organized=%d pending=%d unmatched=%d", ov.OrganizedCount, ov.PendingCount, ov.UnmatchedCount)
	}
	if len(ov.OrganizedRecent) != 1 || !strings.Contains(ov.OrganizedRecent[0].TargetPath, "电影/外语电影/") {
		t.Fatalf("organize_recent=%+v", ov.OrganizedRecent)
	}
	if len(searcher.calls) != 1 || searcher.calls[0] != "星际穿越" {
		t.Fatalf("searcher calls=%v", searcher.calls)
	}

	// 最近任务列表也可查
	rec = do(http.MethodGet, "/api/v1/organize/tasks?limit=10", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks code=%d body=%s", rec.Code, rec.Body.String())
	}
	tasks := decodeJSON[struct {
		Items []organizeTaskJSON `json:"items"`
	}](t, rec)
	if len(tasks.Items) != 1 || tasks.Items[0].State != organize.StateDone {
		t.Fatalf("tasks=%+v", tasks.Items)
	}
}

func TestOrganizeUnmatchedCandidatesRematch(t *testing.T) {
	searcher := &fakeOrganizeSearcher{} // 初始无候选 → 未识别
	srv, _, root := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	writeInboxFile(t, root, "孤岛谜案.2020.1080p.mkv")
	rec := do(http.MethodPost, "/api/v1/organize/scan", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("scan code=%d body=%s", rec.Code, rec.Body.String())
	}
	scan := decodeJSON[struct {
		Results []organizeResultJSON `json:"results"`
	}](t, rec)
	if len(scan.Results) != 1 || scan.Results[0].State != organize.StateUnmatched {
		t.Fatalf("scan results=%+v", scan.Results)
	}
	if _, err := os.Stat(filepath.Join(root, "未识别", "孤岛谜案.2020.1080p.mkv")); err != nil {
		t.Fatalf("未识别文件应落到 未识别/: %v", err)
	}

	rec = do(http.MethodGet, "/api/v1/organize/unmatched", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("unmatched code=%d body=%s", rec.Code, rec.Body.String())
	}
	un := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(un.Items) != 1 || un.Items[0].State != "open" || un.Items[0].FileName != "孤岛谜案.2020.1080p.mkv" {
		t.Fatalf("unmatched items=%+v", un.Items)
	}
	unmatchedID := un.Items[0].ID

	// 候选检索（假 searcher 现在有候选）
	searcher.set(organize.Candidate{
		TMDBID: 888, Kind: "movie", Title: "孤岛谜案", Year: 2020,
		Language: "zh", Country: "CN", Genres: []string{"悬疑"},
	})
	rec = do(http.MethodGet, "/api/v1/organize/candidates?query="+url.QueryEscape("孤岛谜案"), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("candidates code=%d body=%s", rec.Code, rec.Body.String())
	}
	cands := decodeJSON[struct {
		Items []organize.ScoredCandidate `json:"items"`
	}](t, rec)
	if len(cands.Items) != 1 || cands.Items[0].TMDBID != 888 || cands.Items[0].Score <= 0 {
		t.Fatalf("candidates=%+v", cands.Items)
	}

	// 直接提交候选重匹配
	body := fmt.Sprintf(`{"unmatched_id":%d,"candidate":{"tmdb_id":888,"kind":"movie","title":"孤岛谜案","year":2020,"language":"zh","country":"CN","genres":["悬疑"]}}`, unmatchedID)
	rec = do(http.MethodPost, "/api/v1/organize/rematch", body, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("rematch code=%d body=%s", rec.Code, rec.Body.String())
	}
	rm := decodeJSON[struct {
		OK         bool   `json:"ok"`
		State      string `json:"state"`
		TargetPath string `json:"target_path"`
		Category   string `json:"category"`
	}](t, rec)
	if !rm.OK || rm.State != organize.StateDone || rm.Category != "华语电影" {
		t.Fatalf("rematch resp=%+v", rm)
	}
	if !strings.HasPrefix(rm.TargetPath, "电影/华语电影/孤岛谜案 (2020) {tmdbid=888}/") {
		t.Fatalf("rematch target=%q", rm.TargetPath)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rm.TargetPath))); err != nil {
		t.Fatalf("重匹配目标文件不存在: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "未识别", "孤岛谜案.2020.1080p.mkv")); !os.IsNotExist(err) {
		t.Fatalf("未识别/ 下原文件应已移走")
	}

	// 未识别变 resolved：默认列表（仅 open）为空，all=1 有一条 resolved
	rec = do(http.MethodGet, "/api/v1/organize/unmatched", "", "")
	unOpen := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(unOpen.Items) != 0 {
		t.Fatalf("open unmatched 应为空: %+v", unOpen.Items)
	}
	rec = do(http.MethodGet, "/api/v1/organize/unmatched?all=1", "", "")
	unAll := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(unAll.Items) != 1 || unAll.Items[0].State != "resolved" {
		t.Fatalf("all unmatched=%+v", unAll.Items)
	}

	// 重匹配业务错误（找不到未识别条目）→ 422
	rec = do(http.MethodPost, "/api/v1/organize/rematch",
		`{"unmatched_id":99999,"candidate":{"tmdb_id":1,"title":"x","kind":"movie"}}`, "application/json")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rematch 不存在应 422，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 参数错误 → 400
	rec = do(http.MethodPost, "/api/v1/organize/rematch", `{"unmatched_id":0,"query":"x"}`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rematch 缺 unmatched_id 应 400，实际 %d", rec.Code)
	}
	rec = do(http.MethodPost, "/api/v1/organize/rematch", `{"unmatched_id":1}`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rematch 缺候选/检索词应 400，实际 %d", rec.Code)
	}
}

func TestOrganizeRematchByQuery(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	srv, _, root := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	writeInboxFile(t, root, "无名之辈.2018.1080p.mkv")
	rec := do(http.MethodPost, "/api/v1/organize/scan", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("scan code=%d", rec.Code)
	}
	rec = do(http.MethodGet, "/api/v1/organize/unmatched", "", "")
	un := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(un.Items) != 1 {
		t.Fatalf("unmatched items=%+v", un.Items)
	}

	searcher.set(organize.Candidate{
		TMDBID: 999, Kind: "movie", Title: "无名之辈", Year: 2018,
		Language: "zh", Country: "CN", Genres: []string{"喜剧"},
	})
	body := fmt.Sprintf(`{"unmatched_id":%d,"query":"无名之辈"}`, un.Items[0].ID)
	rec = do(http.MethodPost, "/api/v1/organize/rematch", body, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("rematch query code=%d body=%s", rec.Code, rec.Body.String())
	}
	rm := decodeJSON[struct {
		OK         bool   `json:"ok"`
		State      string `json:"state"`
		TargetPath string `json:"target_path"`
	}](t, rec)
	if !rm.OK || rm.State != organize.StateDone || !strings.Contains(rm.TargetPath, "电影/华语电影/无名之辈 (2018) {tmdbid=999}/") {
		t.Fatalf("rematch resp=%+v", rm)
	}
}

func TestOrganizeRulesAPI(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	srv, _, _ := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	rec := do(http.MethodGet, "/api/v1/organize/rules", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET rules code=%d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[struct {
		Rules    []organize.Rule `json:"rules"`
		Declared []string        `json:"declared"`
	}](t, rec)
	if len(got.Rules) != len(organize.DefaultRules().Rules) || len(got.Declared) == 0 {
		t.Fatalf("默认规则不符 rules=%d declared=%v", len(got.Rules), got.Declared)
	}

	// PUT 合法规则往返
	valid := `{"rules":[{"name":"测试华语","when":{"language":["zh"]},"target":"华语"},{"name":"测试欧美","when":{"country":["US","GB"]},"target":"欧美"}]}`
	rec = do(http.MethodPut, "/api/v1/organize/rules", valid, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT rules code=%d body=%s", rec.Code, rec.Body.String())
	}
	putResp := decodeJSON[struct {
		OK    bool            `json:"ok"`
		Rules []organize.Rule `json:"rules"`
	}](t, rec)
	if !putResp.OK || len(putResp.Rules) != 2 || putResp.Rules[0].Target != "华语" {
		t.Fatalf("PUT rules resp=%+v", putResp)
	}
	rec = do(http.MethodGet, "/api/v1/organize/rules", "", "")
	got = decodeJSON[struct {
		Rules    []organize.Rule `json:"rules"`
		Declared []string        `json:"declared"`
	}](t, rec)
	if len(got.Rules) != 2 || len(got.Declared) != 2 {
		t.Fatalf("PUT 后 GET rules=%+v", got)
	}

	// 非法规则：空 target → 400
	rec = do(http.MethodPut, "/api/v1/organize/rules",
		`{"rules":[{"name":"坏规则","when":{"language":["zh"]},"target":""}]}`, "application/json")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("空 target 应 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 非法规则：空条件 → 400
	rec = do(http.MethodPut, "/api/v1/organize/rules",
		`{"rules":[{"name":"坏规则","when":{},"target":"华语"}]}`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空条件应 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 非法 JSON → 400
	rec = do(http.MethodPut, "/api/v1/organize/rules", `{not-json`, "application/json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，实际 %d", rec.Code)
	}
	// 失败后规则未被破坏
	rec = do(http.MethodGet, "/api/v1/organize/rules", "", "")
	got = decodeJSON[struct {
		Rules    []organize.Rule `json:"rules"`
		Declared []string        `json:"declared"`
	}](t, rec)
	if len(got.Rules) != 2 {
		t.Fatalf("非法 PUT 后规则应保持不变，实际 %d 条", len(got.Rules))
	}

	// 分类对照：声明 华语/欧美；尚无实际产出
	rec = do(http.MethodGet, "/api/v1/organize/categories", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET categories code=%d body=%s", rec.Code, rec.Body.String())
	}
	cats := decodeJSON[struct {
		Declared     []string `json:"declared"`
		Actual       []string `json:"actual"`
		OnlyDeclared []string `json:"only_declared"`
		OnlyActual   []string `json:"only_actual"`
	}](t, rec)
	if len(cats.Declared) != 2 || len(cats.OnlyDeclared) != 2 || len(cats.OnlyActual) != 0 {
		t.Fatalf("categories=%+v", cats)
	}
}

func TestOrganizePageSSR(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	srv, _, root := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	writeInboxFile(t, root, "未知影片.2020.1080p.mkv")
	// 先扫描出未识别，让页面有内容可展示
	rec := do(http.MethodPost, "/api/v1/organize/scan", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("scan code=%d", rec.Code)
	}

	rec = do(http.MethodGet, "/organize", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /organize code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"待整理", "未识别", "已整理", "分类对照", "分类规则", "立即扫描", "未知影片.2020.1080p.mkv"} {
		if !strings.Contains(body, want) {
			t.Fatalf("页面缺少文案 %q", want)
		}
	}
	if !strings.Contains(body, `href="/organize"`) {
		t.Fatalf("页面缺少导航链接")
	}

	// 带 rematch 检索参数：候选列出
	searcher.set(organize.Candidate{
		TMDBID: 777, Kind: "movie", Title: "未知影片", OriginalTitle: "Unknown Film", Year: 2020,
		Language: "zh", Country: "CN", Genres: []string{"剧情", "悬疑"},
	})
	rec = do(http.MethodGet, "/organize?rematch=1&q="+url.QueryEscape("未知影片")+"&kind=movie", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /organize?rematch code=%d body=%s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{"重匹配候选", "Unknown Film", "选用", "剧情,悬疑", `value="777"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("候选页面缺少 %q", want)
		}
	}

	// POST /organize/rules 成功 → 303 回 /organize?msg=
	form := url.Values{"rules": {`{"rules":[{"name":"测试","when":{"language":["zh"]},"target":"华语"}]}`}}
	rec = do(http.MethodPost, "/organize/rules", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /organize/rules code=%d body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/organize?") || !strings.Contains(loc, "msg=") {
		t.Fatalf("POST /organize/rules Location=%q", loc)
	}
	// 跟随跳转：看到保存成功消息
	rec = do(http.MethodGet, loc, "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "分类规则已保存") {
		t.Fatalf("跟随跳转 code=%d", rec.Code)
	}

	// POST /organize/rules 非法规则 → 400 且回显用户输入
	badForm := url.Values{"rules": {`{"rules":[{"name":"坏","when":{"language":["zh"]},"target":""}]}`}}
	rec = do(http.MethodPost, "/organize/rules", badForm.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法规则页面应 400，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "规则校验失败") {
		t.Fatalf("失败页面应提示错误")
	}
	if !strings.Contains(rec.Body.String(), "坏") || !strings.Contains(rec.Body.String(), `<textarea`) {
		t.Fatalf("失败页面应回显用户输入的规则 JSON")
	}

	// POST /organize/scan → 303 回 /organize?msg=
	rec = do(http.MethodPost, "/organize/scan", "", "")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/organize?msg=") {
		t.Fatalf("POST /organize/scan code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestOrganizePageRematchForm(t *testing.T) {
	searcher := &fakeOrganizeSearcher{}
	srv, _, root := newOrganizeTestServer(t, searcher)
	do := loginDo(t, srv)

	writeInboxFile(t, root, "测试影片.2021.1080p.mkv")
	rec := do(http.MethodPost, "/api/v1/organize/scan", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("scan code=%d", rec.Code)
	}
	rec = do(http.MethodGet, "/api/v1/organize/unmatched", "", "")
	un := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(un.Items) != 1 {
		t.Fatalf("unmatched=%+v", un.Items)
	}

	// 表单提交候选字段（title/tmdb_id/genres 逗号列表）
	form := url.Values{
		"unmatched_id":   {fmt.Sprintf("%d", un.Items[0].ID)},
		"title":          {"测试影片"},
		"original_title": {"Test Movie"},
		"tmdb_id":        {"4242"},
		"kind":           {"movie"},
		"year":           {"2021"},
		"language":       {"zh"},
		"country":        {"CN"},
		"genres":         {"剧情,喜剧"},
	}
	rec = do(http.MethodPost, "/organize/rematch", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /organize/rematch code=%d body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/organize?") || !strings.Contains(loc, "msg=") {
		t.Fatalf("rematch Location=%q", loc)
	}
	// 文件已落到 电影/华语电影/测试影片 (2021) {tmdbid=4242}/
	matches, err := filepath.Glob(filepath.Join(root, "电影", "华语电影", "测试影片 (2021) {tmdbid=4242}", "*.mkv"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("重匹配目标文件应存在: matches=%v err=%v", matches, err)
	}
	// 未识别应已 resolved
	rec = do(http.MethodGet, "/api/v1/organize/unmatched?all=1", "", "")
	unAll := decodeJSON[struct {
		Items []unmatchedItemJSON `json:"items"`
	}](t, rec)
	if len(unAll.Items) != 1 || unAll.Items[0].State != "resolved" {
		t.Fatalf("unmatched 应 resolved: %+v", unAll.Items)
	}
}
