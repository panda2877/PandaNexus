package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSearchHistoryFullFieldsAndUpgrade(t *testing.T) {
	st, ctx := newTestStore(t)

	id, err := st.InsertSearchRequest(ctx, SearchRequest{
		Keyword: "流浪地球", KeywordNorm: "流浪地球", Type: "movie", Year: "2019",
		ElapsedMS: 321, HitSources: 1, SourceCount: 2, TotalResults: 5, InvalidCount: 1, Cached: true,
		Sources: []SourceStat{
			{Source: "s1", Status: "ok", Count: 5, ElapsedMS: 200},
			{Source: "s2", Status: "failed", Count: 0, ElapsedMS: 121, Error: "超时"},
		},
	}, []SearchResult{
		{Source: "s1", Title: "流浪地球", ShareURL: "https://pan.baidu.com/s/1", PanType: "baidu",
			Quality: "4K", ExtractCode: "abcd", InfoHash: "HASH", Size: "10GB",
			Landing: "offline", InLibrary: true, InLibraryLevel: "resource", PublishedAt: "2024-01-01"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqs, err := st.ListSearchRequests(ctx, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("ListSearchRequests len=%d err=%v", len(reqs), err)
	}
	r := reqs[0]
	if r.ID != id || r.Type != "movie" || r.Year != "2019" || r.TotalResults != 5 ||
		r.InvalidCount != 1 || !r.Cached || r.ElapsedMS != 321 {
		t.Fatalf("请求字段不符: %+v", r)
	}
	if len(r.Sources) != 2 || r.Sources[1].Status != "failed" || r.Sources[1].Error != "超时" || r.Sources[0].Count != 5 {
		t.Fatalf("来源明细不符: %+v", r.Sources)
	}
	results, err := st.ListSearchResults(ctx, id)
	if err != nil || len(results) != 1 {
		t.Fatalf("ListSearchResults len=%d err=%v", len(results), err)
	}
	it := results[0]
	if it.ExtractCode != "abcd" || it.InfoHash != "HASH" || it.Size != "10GB" ||
		it.Landing != "offline" || it.InLibraryLevel != "resource" || !it.InLibrary {
		t.Fatalf("结果字段不符: %+v", it)
	}
}

// TestSearchHistoryLegacySchemaUpgrade 验证旧库（无新增列）可自动升级并读出默认值。
func TestSearchHistoryLegacySchemaUpgrade(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.db.ExecContext(ctx, `
CREATE TABLE search_request (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  keyword TEXT NOT NULL DEFAULT '',
  keyword_norm TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL DEFAULT '',
  elapsed_ms INTEGER NOT NULL DEFAULT 0,
  hit_sources INTEGER NOT NULL DEFAULT 0,
  source_count INTEGER NOT NULL DEFAULT 0,
  detail_json TEXT NOT NULL DEFAULT ''
);
CREATE TABLE search_result (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id INTEGER NOT NULL,
  source TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  share_url TEXT NOT NULL DEFAULT '',
  pan_type TEXT NOT NULL DEFAULT '',
  quality TEXT NOT NULL DEFAULT '',
  in_library INTEGER NOT NULL DEFAULT 0,
  published_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT ''
);
INSERT INTO search_request (keyword, keyword_norm, started_at, elapsed_ms, hit_sources, source_count, detail_json)
VALUES ('旧关键字', '旧关键字', '2024-01-01T00:00:00Z', 10, 1, 1, '');
`); err != nil {
		t.Fatal(err)
	}
	reqs, err := st.ListSearchRequests(ctx, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("旧库读取失败 len=%d err=%v", len(reqs), err)
	}
	if reqs[0].Keyword != "旧关键字" || reqs[0].Type != "" || reqs[0].Cached {
		t.Fatalf("旧库默认值不符: %+v", reqs[0])
	}
	// 升级后仍可正常插入新记录
	if _, err := st.InsertSearchRequest(ctx, SearchRequest{Keyword: "新", TotalResults: 3}, []SearchResult{{Title: "x", ExtractCode: "e"}}); err != nil {
		t.Fatalf("旧库升级后插入失败: %v", err)
	}
}

func TestSettingGetSet(t *testing.T) {
	st, ctx := newTestStore(t)
	if _, err := st.GetSetting(ctx, "netdisk.p115.dir.inbox"); err == nil {
		t.Fatal("missing key should error")
	}
	if err := st.SetSetting(ctx, "netdisk.p115.dir.inbox", `{"cid":"201","path":"/媒体库"}`); err != nil {
		t.Fatalf("set: %v", err)
	}
	v, err := st.GetSetting(ctx, "netdisk.p115.dir.inbox")
	if err != nil || v != `{"cid":"201","path":"/媒体库"}` {
		t.Fatalf("get = %q err=%v", v, err)
	}
	// upsert 覆盖
	if err := st.SetSetting(ctx, "netdisk.p115.dir.inbox", `{"cid":"999","path":"/新"}`); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if v, _ := st.GetSetting(ctx, "netdisk.p115.dir.inbox"); v != `{"cid":"999","path":"/新"}` {
		t.Fatalf("after upsert = %q", v)
	}
}
