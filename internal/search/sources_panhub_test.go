package search

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newTestPanHubSource(t *testing.T, site, base string, opts map[string]string, client *http.Client) *panHubSource {
	t.Helper()
	merged := map[string]string{"site": site}
	for k, v := range opts {
		merged[k] = v
	}
	spec := SourceSpec{
		Name:    site + "-test",
		Kind:    site,
		URL:     base,
		Enabled: true,
		Options: merged,
	}
	meta := SourceMeta{Name: spec.Name, Kind: site, Enabled: true}
	src := newPanHubSource(meta, client, spec, site)
	if src == nil {
		t.Fatalf("newPanHubSource(%s) returned nil", site)
	}
	ps, ok := src.(*panHubSource)
	if !ok {
		t.Fatalf("unexpected source type %T", src)
	}
	return ps
}

const melostFixture = `{
  "code": 200,
  "msg": "请求成功",
  "data": {
    "total": 5,
    "list": [
      {
        "disk_id": "a1",
        "disk_name": "[日漫]<em>葬送的芙莉莲</em>.全28集.1080P",
        "disk_pass": "",
        "disk_type": "QUARK",
        "share_user": "u1",
        "shared_time": "2026-08-04 20:13:10",
        "tags": "None",
        "link": "https://pan.quark.cn/s/aaa",
        "size": 0
      },
      {
        "disk_id": "a2",
        "disk_name": "[日漫]葬送的芙莉莲 重复链接 1080P",
        "disk_pass": "",
        "disk_type": "QUARK",
        "shared_time": "2026-08-04 20:13:10",
        "link": "https://pan.quark.cn/s/aaa",
        "size": "0"
      },
      {
        "disk_id": "a3",
        "disk_name": "葬送的芙莉莲 4K 百度",
        "disk_pass": "ab12",
        "disk_type": "BDY",
        "shared_time": "",
        "link": "https://pan.baidu.com/s/bbb?pwd=ab12",
        "size": "12GB"
      },
      {
        "disk_id": "a4",
        "disk_name": "葬送的芙莉莲 115 4K",
        "disk_pass": "xy12",
        "disk_type": "115",
        "shared_time": "2026-08-05 09:00:00",
        "link": "https://115.com/s/ccc?password=xy12",
        "size": 20480
      },
      {
        "disk_id": "a5",
        "disk_name": "无关外部链接",
        "disk_pass": "",
        "disk_type": "",
        "link": "https://example.com/foo",
        "size": "0"
      }
    ]
  }
}`

func TestPanHubMelostAdapter(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotQ string
	var gotPage float64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/search/disk" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotMethod = r.Method
		gotQ, _ = body["q"].(string)
		gotPage, _ = body["page"].(float64)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(melostFixture))
	}))
	defer srv.Close()

	src := newTestPanHubSource(t, panHubSiteMelost, srv.URL, map[string]string{"pages": "1"}, srv.Client())
	items, err := src.Fetch(context.Background(), "葬送的芙莉莲")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	mu.Lock()
	if gotMethod != http.MethodPost || gotQ != "葬送的芙莉莲" || gotPage != 1 {
		t.Errorf("request mismatch: method=%q q=%q page=%v", gotMethod, gotQ, gotPage)
	}
	mu.Unlock()

	if len(items) != 3 {
		t.Fatalf("want 3 items (dedupe/skip invalid), got %d: %+v", len(items), items)
	}

	quark := items[0]
	if quark.PanType != "quark" || !quark.IsQuark || quark.Landing != LandingTransfer {
		t.Errorf("quark item class mismatch: %+v", quark)
	}
	if !strings.Contains(quark.Title, "葬送的芙莉莲") || strings.Contains(quark.Title, "<em>") {
		t.Errorf("quark title not cleaned: %q", quark.Title)
	}
	if quark.Quality != "1080p" {
		t.Errorf("quark quality = %q, want 1080p", quark.Quality)
	}
	if quark.ShareURL != "https://pan.quark.cn/s/aaa" {
		t.Errorf("quark share url = %q", quark.ShareURL)
	}
	if quark.ExtractCode != "" {
		t.Errorf("quark extract code = %q, want empty", quark.ExtractCode)
	}
	if quark.PublishedAt != "2026-08-04T20:13:10" {
		t.Errorf("quark publishedAt = %q", quark.PublishedAt)
	}
	if quark.Size != "" {
		t.Errorf("quark size = %q, want empty (size=0 normalized)", quark.Size)
	}

	baidu := items[1]
	if baidu.PanType != "baidu" || baidu.Landing != LandingTransfer {
		t.Errorf("baidu item class mismatch: %+v", baidu)
	}
	if baidu.ExtractCode != "ab12" {
		t.Errorf("baidu extract code = %q, want ab12", baidu.ExtractCode)
	}
	if baidu.Quality != "4K" {
		t.Errorf("baidu quality = %q, want 4K", baidu.Quality)
	}
	if baidu.Size != "12GB" {
		t.Errorf("baidu size = %q, want 12GB", baidu.Size)
	}

	pan115 := items[2]
	if pan115.PanType != "115" || pan115.Landing != LandingTransfer {
		t.Errorf("115 item class mismatch: %+v", pan115)
	}
	if pan115.ExtractCode != "xy12" {
		t.Errorf("115 extract code = %q, want xy12", pan115.ExtractCode)
	}
	if pan115.Quality != "4K" {
		t.Errorf("115 quality = %q, want 4K", pan115.Quality)
	}
	if pan115.Size != "20480" {
		t.Errorf("115 size = %q, want 20480 (numeric size tolerated)", pan115.Size)
	}
}

const quark4kFixture = `{
  "data": [
    {
      "type": "discussions",
      "id": "34",
      "attributes": {
        "title": "[美剧] 波西·杰克逊 第三季 (2026) 4K",
        "createdAt": "2026-12-07T07:38:34+00:00"
      },
      "relationships": {
        "mostRelevantPost": {"data": null},
        "firstPost": {"data": {"type": "posts", "id": "34"}}
      }
    },
    {
      "type": "discussions",
      "id": "35",
      "attributes": {
        "title": "波西·杰克逊 1080p 阿里",
        "createdAt": "2026-12-08T00:00:00+00:00"
      },
      "relationships": {
        "mostRelevantPost": {"data": {"type": "posts", "id": "99"}}
      }
    },
    {
      "type": "discussions",
      "id": "36",
      "attributes": {
        "title": "无关标题 1080p",
        "createdAt": "2026-12-09T00:00:00+00:00"
      },
      "relationships": {
        "firstPost": {"data": {"type": "posts", "id": "36"}}
      }
    }
  ],
  "included": [
    {
      "type": "posts",
      "id": "34",
      "attributes": {
        "contentHtml": "<p>夸克网盘：<a href=\"https://pan.quark.cn/s/q1\">https://pan.quark.cn/s/q1</a></p><p>重复：<a href=\"https://pan.quark.cn/s/q1\">dup</a></p><p>百度网盘 提取码：cd34 <a href=\"https://pan.baidu.com/s/1abc\">https://pan.baidu.com/s/1abc</a></p>"
      }
    },
    {
      "type": "posts",
      "id": "99",
      "attributes": {
        "contentHtml": "<p>阿里云盘：<a href=\"https://www.aliyundrive.com/s/ali1\">https://www.aliyundrive.com/s/ali1</a></p>"
      }
    },
    {
      "type": "posts",
      "id": "36",
      "attributes": {
        "contentHtml": "<p><a href=\"https://pan.quark.cn/s/other\">https://pan.quark.cn/s/other</a></p>"
      }
    }
  ]
}`

func TestPanHubQuark4kAdapter(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotQ, gotInclude, gotLimit string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/discussions" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		mu.Lock()
		gotMethod = r.Method
		gotQ = q.Get("filter[q]")
		gotInclude = q.Get("include")
		gotLimit = q.Get("page[limit]")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(quark4kFixture))
	}))
	defer srv.Close()

	src := newTestPanHubSource(t, panHubSiteQuark4k, srv.URL, nil, srv.Client())
	items, err := src.Fetch(context.Background(), "波西·杰克逊")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	mu.Lock()
	if gotMethod != http.MethodGet || gotQ != "波西·杰克逊" || gotLimit != "50" || !strings.Contains(gotInclude, "mostRelevantPost") {
		t.Errorf("request mismatch: method=%q q=%q include=%q limit=%q", gotMethod, gotQ, gotInclude, gotLimit)
	}
	mu.Unlock()

	if len(items) != 3 {
		t.Fatalf("want 3 items, got %d: %+v", len(items), items)
	}

	quark := items[0]
	if quark.PanType != "quark" || !quark.IsQuark || quark.Landing != LandingTransfer {
		t.Errorf("quark item class mismatch: %+v", quark)
	}
	if !strings.Contains(quark.Title, "波西·杰克逊") || strings.Contains(quark.Title, "<em>") {
		t.Errorf("quark title = %q", quark.Title)
	}
	if quark.ExtractCode != "" {
		t.Errorf("quark extract code = %q, want empty (must not borrow baidu code)", quark.ExtractCode)
	}
	if quark.Quality != "4K" {
		t.Errorf("quark quality = %q, want 4K", quark.Quality)
	}
	if quark.PublishedAt != "2026-12-07T07:38:34+00:00" {
		t.Errorf("quark publishedAt = %q", quark.PublishedAt)
	}

	baidu := items[1]
	if baidu.PanType != "baidu" || baidu.Landing != LandingTransfer {
		t.Errorf("baidu item class mismatch: %+v", baidu)
	}
	if baidu.ExtractCode != "cd34" {
		t.Errorf("baidu extract code = %q, want cd34", baidu.ExtractCode)
	}
	if baidu.ShareURL != "https://pan.baidu.com/s/1abc" {
		t.Errorf("baidu share url = %q", baidu.ShareURL)
	}

	ali := items[2]
	if ali.PanType != "other" || ali.Landing != LandingDisplay {
		t.Errorf("aliyun item class mismatch: %+v", ali)
	}
	if ali.ShareURL != "https://www.aliyundrive.com/s/ali1" {
		t.Errorf("aliyun share url = %q", ali.ShareURL)
	}
	if !strings.Contains(ali.Title, "波西·杰克逊 1080p") {
		t.Errorf("aliyun title = %q", ali.Title)
	}
	if ali.Quality != "1080p" {
		t.Errorf("aliyun quality = %q, want 1080p", ali.Quality)
	}
}

func TestPanHubDyyjvAdapter(t *testing.T) {
	var mu sync.Mutex
	var gotSearch, gotPerPage string
	var detail101, detail102, detail103 int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wp-json/wp/v2/search":
			q := r.URL.Query()
			mu.Lock()
			gotSearch = q.Get("search")
			gotPerPage = q.Get("per_page")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"id":101,"title":"日漫｜<em>葬送的芙莉莲</em> 第二季 (2026) 4K","url":"/101.html"},
				{"id":102,"title":"葬送的芙莉莲 (2023)","url":"/102.html"},
				{"id":103,"title":"第三个 (2022) 1080p","url":"/103.html"}
			]`))
		case "/101.html":
			atomic.AddInt32(&detail101, 1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>
				<h1>葬送的芙莉莲 第二季</h1>
				<p>夸克网盘：<a href="https://pan.quark.cn/s/dq1">https://pan.quark.cn/s/dq1</a></p>
				<p>百度网盘：<a href="https://pan.baidu.com/s/1db?pwd=dy12">https://pan.baidu.com/s/1db?pwd=dy12</a> 提取码：dy12</p>
				<p>115：<a href="https://115.com/s/d115?password=pp11">https://115.com/s/d115?password=pp11</a></p>
			</body></html>`))
		case "/102.html":
			atomic.AddInt32(&detail102, 1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>
				<p><a href="https://pan.quark.cn/s/dq1">重复夸克链接</a></p>
				<p>阿里云盘：<a href="https://www.aliyundrive.com/s/ali9">https://www.aliyundrive.com/s/ali9</a></p>
			</body></html>`))
		case "/103.html":
			atomic.AddInt32(&detail103, 1)
			_, _ = w.Write([]byte(`<html><body></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, map[string]string{"max_details": "2"}, srv.Client())
	items, err := src.Fetch(context.Background(), "葬送的芙莉莲")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	mu.Lock()
	if gotSearch != "葬送的芙莉莲" || gotPerPage != "10" {
		t.Errorf("search query mismatch: search=%q per_page=%q", gotSearch, gotPerPage)
	}
	mu.Unlock()

	if n := atomic.LoadInt32(&detail101); n != 1 {
		t.Errorf("detail /101.html fetched %d times, want 1", n)
	}
	if n := atomic.LoadInt32(&detail102); n != 1 {
		t.Errorf("detail /102.html fetched %d times, want 1", n)
	}
	if n := atomic.LoadInt32(&detail103); n != 0 {
		t.Errorf("detail /103.html fetched %d times, want 0 (max_details=2)", n)
	}

	if len(items) != 4 {
		t.Fatalf("want 4 items (quark dup + aliyun dedupe), got %d: %+v", len(items), items)
	}

	quark := items[0]
	if quark.PanType != "quark" || quark.Landing != LandingTransfer {
		t.Errorf("quark item class mismatch: %+v", quark)
	}
	if !strings.Contains(quark.Title, "葬送的芙莉莲") || strings.Contains(quark.Title, "<em>") {
		t.Errorf("quark title = %q", quark.Title)
	}
	if quark.Quality != "4K" {
		t.Errorf("quark quality = %q, want 4K", quark.Quality)
	}
	if quark.ExtractCode != "" {
		t.Errorf("quark extract code = %q, want empty", quark.ExtractCode)
	}

	baidu := items[1]
	if baidu.PanType != "baidu" || baidu.Landing != LandingTransfer {
		t.Errorf("baidu item class mismatch: %+v", baidu)
	}
	if baidu.ExtractCode != "dy12" {
		t.Errorf("baidu extract code = %q, want dy12", baidu.ExtractCode)
	}

	pan115 := items[2]
	if pan115.PanType != "115" || pan115.Landing != LandingTransfer {
		t.Errorf("115 item class mismatch: %+v", pan115)
	}
	if pan115.ExtractCode != "pp11" {
		t.Errorf("115 extract code = %q, want pp11", pan115.ExtractCode)
	}

	ali := items[3]
	if ali.PanType != "other" || ali.Landing != LandingDisplay {
		t.Errorf("aliyun item class mismatch: %+v", ali)
	}
	if ali.ShareURL != "https://www.aliyundrive.com/s/ali9" {
		t.Errorf("aliyun share url = %q", ali.ShareURL)
	}
	if ali.Title != "葬送的芙莉莲 (2023)" {
		t.Errorf("aliyun title = %q", ali.Title)
	}
	if ali.PublishedAt != "" {
		t.Errorf("unexpected publishedAt %q", ali.PublishedAt)
	}
}

func TestPanHubErrorSemantics(t *testing.T) {
	t.Run("melost http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteMelost, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("want HTTP 500 error, got %v", err)
		}
	})

	t.Run("melost business error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":500,"msg":"站点维护","data":null}`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteMelost, srv.URL, nil, srv.Client())
		_, err := src.Fetch(context.Background(), "x")
		if err == nil || !strings.Contains(err.Error(), "code=500") {
			t.Fatalf("want business error, got %v", err)
		}
	})

	t.Run("melost bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`<html>cloudflare challenge</html>`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteMelost, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil {
			t.Fatal("want parse error, got nil")
		}
	})

	t.Run("quark4k http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteQuark4k, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("quark4k bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteQuark4k, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil {
			t.Fatal("want parse error, got nil")
		}
	})

	t.Run("quark4k empty data", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[],"included":[]}`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteQuark4k, srv.URL, nil, srv.Client())
		items, err := src.Fetch(context.Background(), "x")
		if err != nil || len(items) != 0 {
			t.Fatalf("want empty nil error, got items=%v err=%v", items, err)
		}
	})

	t.Run("dyyjv search http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("dyyjv empty search", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[]`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, nil, srv.Client())
		items, err := src.Fetch(context.Background(), "x")
		if err != nil || len(items) != 0 {
			t.Fatalf("want empty nil error, got items=%v err=%v", items, err)
		}
	})

	t.Run("dyyjv all details fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/wp-json/wp/v2/search" {
				_, _ = w.Write([]byte(`[{"id":201,"title":"测试 1080p","url":"/201.html"},{"id":202,"title":"测试2 1080p","url":"/202.html"}]`))
				return
			}
			http.Error(w, "detail boom", http.StatusBadGateway)
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, nil, srv.Client())
		_, err := src.Fetch(context.Background(), "测试")
		if err == nil || !strings.Contains(err.Error(), "全部抓取失败") {
			t.Fatalf("want all-details-failed error, got %v", err)
		}
	})

	t.Run("dyyjv partial detail failure with results", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/wp-json/wp/v2/search":
				_, _ = w.Write([]byte(`[{"id":301,"title":"测试 4K","url":"/301.html"},{"id":302,"title":"测试2 1080p","url":"/302.html"}]`))
			case "/301.html":
				_, _ = w.Write([]byte(`<html><body><p><a href="https://pan.quark.cn/s/partial">x</a></p></body></html>`))
			default:
				http.Error(w, "detail boom", http.StatusBadGateway)
			}
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, nil, srv.Client())
		items, err := src.Fetch(context.Background(), "测试")
		if err != nil {
			t.Fatalf("partial failure with parsed items should not error, got %v", err)
		}
		if len(items) != 1 || items[0].ShareURL != "https://pan.quark.cn/s/partial" {
			t.Fatalf("unexpected items: %+v", items)
		}
	})

	t.Run("dyyjv relative detail path override", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/custom/search":
				_, _ = w.Write([]byte(`[{"id":401,"title":"覆盖测试 1080p","url":"https://example.com/post"}]`))
			case "/post/401":
				_, _ = w.Write([]byte(`<html><body><p>百度：<a href="https://pan.baidu.com/s/1over?pwd=ov12">链接</a></p></body></html>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSiteDyyjv, srv.URL, map[string]string{
			"api_path":    "/custom/search",
			"detail_path": "/post/{id}",
		}, srv.Client())
		items, err := src.Fetch(context.Background(), "覆盖测试")
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(items) != 1 || items[0].PanType != "baidu" || items[0].ExtractCode != "ov12" {
			t.Fatalf("unexpected items: %+v", items)
		}
	})

	t.Run("invalid base url ignored", func(t *testing.T) {
		spec := SourceSpec{Name: "bad", Kind: "melost", URL: "ftp://bad", Enabled: true}
		if src := newPanHubSource(SourceMeta{Name: "bad", Kind: "melost"}, nil, spec, "melost"); src != nil {
			t.Fatalf("want nil source for invalid base URL, got %T", src)
		}
	})
}

func TestBuildSourcesPanHub(t *testing.T) {
	specs := []SourceSpec{
		{Name: "melost", Kind: "panhub", URL: "https://www.melost.cn", Enabled: true, Tags: "pan,quark", Options: map[string]string{"site": "melost"}},
		{Name: "quark4k", Kind: "quark4k", URL: "https://quark4k.com", Enabled: true, Priority: 40},
		{Name: "dyyjv", Kind: "panhub", URL: "https://dyyjv.com", Enabled: true, Options: map[string]string{"site": "dyyjv"}},
		{Name: "infer-melost", Kind: "melost", Enabled: true},
		{Name: "pansearch", Kind: "pansearch", Enabled: true},
		{Name: "ouge", Kind: "panhub", URL: "https://woog.nxog.eu.org", Enabled: true, Options: map[string]string{"site": "ouge"}},
		{Name: "wanou", Kind: "wanou", Enabled: true},
		{Name: "bad-site", Kind: "panhub", URL: "https://example.com", Enabled: true, Options: map[string]string{"site": "unknown"}},
		{Name: "unknown-kind", Kind: "nope", Enabled: true},
	}
	sources := BuildSources(specs, nil)
	if len(sources) != 7 {
		t.Fatalf("want 7 sources (invalid/unknown skipped), got %d", len(sources))
	}

	wantSites := []string{panHubSiteMelost, panHubSiteQuark4k, panHubSiteDyyjv, panHubSiteMelost, panHubSitePansearch, panHubSiteOuge, panHubSiteWanou}
	wantBases := []string{"https://www.melost.cn", "https://quark4k.com", "https://dyyjv.com", "https://www.melost.cn", "https://www.pansearch.me", "https://woog.nxog.eu.org", "https://woog.nxog.eu.org"}
	for i, src := range sources {
		ps, ok := src.(*panHubSource)
		if !ok {
			t.Fatalf("source %d type = %T, want *panHubSource", i, src)
		}
		if ps.site != wantSites[i] {
			t.Errorf("source %d site = %q, want %q", i, ps.site, wantSites[i])
		}
		if ps.baseURL != wantBases[i] {
			t.Errorf("source %d baseURL = %q, want %q", i, ps.baseURL, wantBases[i])
		}
	}
	if sources[0].Meta().Kind != "panhub" || sources[1].Meta().Kind != "quark4k" || sources[3].Meta().Kind != "melost" {
		t.Errorf("meta kinds mismatch: %q %q %q", sources[0].Meta().Kind, sources[1].Meta().Kind, sources[3].Meta().Kind)
	}
	if sources[0].Meta().Tags != "pan,quark" || sources[1].Meta().Priority != 40 {
		t.Errorf("meta passthrough mismatch: %+v %+v", sources[0].Meta(), sources[1].Meta())
	}
}

func TestPanHubURLOverrideAndCodeExtraction(t *testing.T) {
	// Options api_path 覆盖 + URL 覆盖 base（用 httptest）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/custom/disk" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"list":[]}}`))
	}))
	defer srv.Close()
	src := newTestPanHubSource(t, panHubSiteMelost, srv.URL, map[string]string{"api_path": "/custom/disk"}, srv.Client())
	items, err := src.Fetch(context.Background(), "anything")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("want empty items, got %v", items)
	}
}

func TestPanHubExtractLinks(t *testing.T) {
	page := `<p>链接1：<a href="https://pan.quark.cn/s/abc">https://pan.quark.cn/s/abc</a></p>
<p>链接2：<a href="https://pan.baidu.com/s/1def?pwd=zz99">https://pan.baidu.com/s/1def?pwd=zz99</a></p>
<p><a href="https://115.com/s/ghi?password=aa11">115</a></p>
<p><a href="https://example.com/not-pan">not pan</a></p>
<p>纯文本：https://www.aliyundrive.com/s/txt1</p>
<p>截断：https://pan.quark.cn/s/abcdef...</p>`
	refs := extractPanHubLinkRefs(page, "https://dyyjv.com/1.html")
	if len(refs) != 4 {
		t.Fatalf("want 4 valid refs, got %d: %+v", len(refs), refs)
	}
	want := map[string]string{
		"https://pan.quark.cn/s/abc":            "",
		"https://pan.baidu.com/s/1def?pwd=zz99": "zz99",
		"https://115.com/s/ghi?password=aa11":   "aa11",
		"https://www.aliyundrive.com/s/txt1":    "",
	}
	for _, ref := range refs {
		w, ok := want[ref.URL]
		if !ok {
			t.Errorf("unexpected ref %+v", ref)
			continue
		}
		if ref.Code != w {
			t.Errorf("ref %s code = %q, want %q", ref.URL, ref.Code, w)
		}
	}
	_ = refs
}

const pansearchFixture = `{
  "pageProps": {
    "data": {
      "total": 2,
      "data": [
        {
          "id": 1,
          "content": "名称：葬送的芙莉莲 S01 1080p<br>链接：<a class=\"resource-link\" href=\"https://pan.quark.cn/s/psq1\">https://pan.quark.cn/s/psq1</a><br>提取码：ps88",
          "pan": "QUARK",
          "image": "https://img.example/1.jpg",
          "time": "2026-12-20T10:00:00Z"
        },
        {
          "id": 2,
          "content": "名称：葬送的芙莉莲 4K<br><a class=\"resource-link\" href=\"https://pan.baidu.com/s/1psb\">链接</a> 提取码：bd99",
          "pan": "BD",
          "image": "",
          "time": "2026-12-19 08:30:00"
        },
        {
          "id": 3,
          "content": "名称：重复链接<br><a href=\"https://pan.quark.cn/s/psq1\">dup</a>",
          "pan": "QUARK",
          "image": "",
          "time": ""
        },
        {
          "id": 4,
          "content": "名称：外部无效链接<br><a href=\"https://example.com/x\">x</a>",
          "pan": "",
          "image": "",
          "time": ""
        }
      ]
    }
  }
}`

func TestPanHubPansearchAdapter(t *testing.T) {
	var mu sync.Mutex
	var gotPagePath, gotMethod, gotKeyword, gotOffset string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			mu.Lock()
			gotPagePath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><script>{"buildId":"testbuild"}</script></head><body>ok</body></html>`))
		case "/_next/data/testbuild/search.json":
			q := r.URL.Query()
			mu.Lock()
			gotMethod = r.Method
			gotKeyword = q.Get("keyword")
			gotOffset = q.Get("offset")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(pansearchFixture))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, map[string]string{"pages": "1"}, srv.Client())
	items, err := src.Fetch(context.Background(), "葬送的芙莉莲")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	mu.Lock()
	if gotPagePath != "/search" || gotMethod != http.MethodGet || gotKeyword != "葬送的芙莉莲" || gotOffset != "0" {
		t.Errorf("request mismatch: page=%q method=%q keyword=%q offset=%q", gotPagePath, gotMethod, gotKeyword, gotOffset)
	}
	mu.Unlock()

	if len(items) != 2 {
		t.Fatalf("want 2 items (dedupe/skip invalid), got %d: %+v", len(items), items)
	}

	quark := items[0]
	if quark.PanType != "quark" || !quark.IsQuark || quark.Landing != LandingTransfer {
		t.Errorf("quark item class mismatch: %+v", quark)
	}
	if quark.Title != "葬送的芙莉莲 S01 1080p" {
		t.Errorf("quark title = %q", quark.Title)
	}
	if quark.ExtractCode != "ps88" {
		t.Errorf("quark extract code = %q, want ps88", quark.ExtractCode)
	}
	if quark.Quality != "1080p" {
		t.Errorf("quark quality = %q, want 1080p", quark.Quality)
	}
	if quark.PublishedAt != "2026-12-20T10:00:00Z" {
		t.Errorf("quark publishedAt = %q", quark.PublishedAt)
	}

	baidu := items[1]
	if baidu.PanType != "baidu" || baidu.Landing != LandingTransfer {
		t.Errorf("baidu item class mismatch: %+v", baidu)
	}
	if baidu.Title != "葬送的芙莉莲 4K" {
		t.Errorf("baidu title = %q", baidu.Title)
	}
	if baidu.ExtractCode != "bd99" {
		t.Errorf("baidu extract code = %q, want bd99", baidu.ExtractCode)
	}
	if baidu.Quality != "4K" {
		t.Errorf("baidu quality = %q, want 4K", baidu.Quality)
	}
	if baidu.PublishedAt != "2026-12-19T08:30:00" {
		t.Errorf("baidu publishedAt = %q", baidu.PublishedAt)
	}
}

const nxogFixture = `{
  "code": 1,
  "msg": "ok",
  "page": 1,
  "pagecount": 1,
  "limit": 20,
  "total": 3,
  "list": [
    {
      "vod_id": 1,
      "vod_name": "葬送的芙莉莲 1080p",
      "vod_down_from": "KG$$$BD$$$UC$$$XX$$$115",
      "vod_down_url": "https://pan.quark.cn/s/nq1$$$https://pan.baidu.com/s/1nb?pwd=nb12$$$https://drive.uc.cn/s/uc1$$$https://example.com/bad$$$https://115.com/s/n115?password=pp22",
      "vod_pubdate": "2026-12-21",
      "vod_year": "2023"
    },
    {
      "vod_id": 2,
      "vod_name": "葬送的芙莉莲 4K",
      "vod_down_from": "KG$$$BD",
      "vod_down_url": "https://pan.quark.cn/s/nq1$$$https://www.aliyundrive.com/s/nali1",
      "vod_pubdate": "",
      "vod_time": "2026-12-22 09:00:00"
    },
    {
      "vod_id": 3,
      "vod_name": "",
      "vod_down_from": "KG",
      "vod_down_url": "https://pan.quark.cn/s/empty",
      "vod_pubdate": ""
    }
  ]
}`

func TestPanHubNxogAdapters(t *testing.T) {
	for _, tc := range []struct {
		name string
		site string
	}{
		{name: "ouge", site: panHubSiteOuge},
		{name: "wanou", site: panHubSiteWanou},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotPath, gotMethod, gotAc, gotWd string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				mu.Lock()
				gotPath = r.URL.Path
				gotMethod = r.Method
				gotAc = q.Get("ac")
				gotWd = q.Get("wd")
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(nxogFixture))
			}))
			defer srv.Close()

			src := newTestPanHubSource(t, tc.site, srv.URL, nil, srv.Client())
			items, err := src.Fetch(context.Background(), "葬送的芙莉莲")
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}

			mu.Lock()
			if gotPath != "/api.php/provide/vod" || gotMethod != http.MethodGet || gotAc != "detail" || gotWd != "葬送的芙莉莲" {
				t.Errorf("request mismatch: path=%q method=%q ac=%q wd=%q", gotPath, gotMethod, gotAc, gotWd)
			}
			mu.Unlock()

			if len(items) != 5 {
				t.Fatalf("want 5 items (dedupe/invalid/empty-title skipped), got %d: %+v", len(items), items)
			}

			quark := items[0]
			if quark.PanType != "quark" || quark.Landing != LandingTransfer || quark.Title != "葬送的芙莉莲 1080p" || quark.Quality != "1080p" {
				t.Errorf("quark item mismatch: %+v", quark)
			}
			if quark.PublishedAt != "2026-12-21" {
				t.Errorf("quark publishedAt = %q", quark.PublishedAt)
			}

			baidu := items[1]
			if baidu.PanType != "baidu" || baidu.Landing != LandingTransfer || baidu.ExtractCode != "nb12" {
				t.Errorf("baidu item mismatch: %+v", baidu)
			}

			uc := items[2]
			if uc.PanType != "other" || uc.Landing != LandingDisplay || uc.ShareURL != "https://drive.uc.cn/s/uc1" {
				t.Errorf("uc item mismatch: %+v", uc)
			}

			pan115 := items[3]
			if pan115.PanType != "115" || pan115.Landing != LandingTransfer || pan115.ExtractCode != "pp22" {
				t.Errorf("115 item mismatch: %+v", pan115)
			}

			ali := items[4]
			if ali.PanType != "other" || ali.Title != "葬送的芙莉莲 4K" || ali.Quality != "4K" {
				t.Errorf("aliyun item mismatch: %+v", ali)
			}
			if ali.ShareURL != "https://www.aliyundrive.com/s/nali1" || ali.PublishedAt != "2026-12-22T09:00:00" {
				t.Errorf("aliyun item fields mismatch: %+v", ali)
			}
		})
	}
}

func TestPanHubRemainingErrorSemantics(t *testing.T) {
	t.Run("pansearch missing buildId", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`<html><body>no next data</body></html>`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "buildId") {
			t.Fatalf("want missing buildId error, got %v", err)
		}
	})

	t.Run("pansearch api http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search" {
				_, _ = w.Write([]byte(`<script>{"buildId":"b1"}</script>`))
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("want HTTP 500 error, got %v", err)
		}
	})

	t.Run("pansearch bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search" {
				_, _ = w.Write([]byte(`<script>{"buildId":"b1"}</script>`))
				return
			}
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, nil, srv.Client())
		if _, err := src.Fetch(context.Background(), "x"); err == nil {
			t.Fatal("want parse error, got nil")
		}
	})

	t.Run("pansearch empty data", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search" {
				_, _ = w.Write([]byte(`<script>{"buildId":"b1"}</script>`))
				return
			}
			_, _ = w.Write([]byte(`{"pageProps":{"data":{"total":0,"data":[]}}}`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, nil, srv.Client())
		items, err := src.Fetch(context.Background(), "x")
		if err != nil || len(items) != 0 {
			t.Fatalf("want empty nil error, got items=%v err=%v", items, err)
		}
	})

	t.Run("pansearch build_id and data_path override", func(t *testing.T) {
		var gotPath, gotKeyword string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotKeyword = r.URL.Query().Get("keyword")
			_, _ = w.Write([]byte(`{"pageProps":{"data":{"total":1,"data":[{"id":1,"content":"名称：覆盖测试 4K<br><a class=\"resource-link\" href=\"https://pan.quark.cn/s/ov1\">x</a>","time":""}]}}}`))
		}))
		defer srv.Close()
		src := newTestPanHubSource(t, panHubSitePansearch, srv.URL, map[string]string{
			"build_id":  "fix1",
			"data_path": "/custom/{build_id}/search.json",
		}, srv.Client())
		items, err := src.Fetch(context.Background(), "覆盖测试")
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if gotPath != "/custom/fix1/search.json" || gotKeyword != "覆盖测试" {
			t.Errorf("request mismatch: path=%q keyword=%q", gotPath, gotKeyword)
		}
		if len(items) != 1 || items[0].PanType != "quark" {
			t.Fatalf("unexpected items: %+v", items)
		}
	})

	for _, tc := range []struct {
		name string
		site string
	}{
		{name: "ouge", site: panHubSiteOuge},
		{name: "wanou", site: panHubSiteWanou},
	} {
		t.Run(tc.name+" http 500", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			}))
			defer srv.Close()
			src := newTestPanHubSource(t, tc.site, srv.URL, nil, srv.Client())
			if _, err := src.Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
				t.Fatalf("want HTTP 500 error, got %v", err)
			}
		})

		t.Run(tc.name+" business error", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"code":500,"msg":"上游维护","list":[]}`))
			}))
			defer srv.Close()
			src := newTestPanHubSource(t, tc.site, srv.URL, nil, srv.Client())
			if _, err := src.Fetch(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "code=500") {
				t.Fatalf("want business error, got %v", err)
			}
		})

		t.Run(tc.name+" bad json", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`<html>cloudflare challenge</html>`))
			}))
			defer srv.Close()
			src := newTestPanHubSource(t, tc.site, srv.URL, nil, srv.Client())
			if _, err := src.Fetch(context.Background(), "x"); err == nil {
				t.Fatal("want parse error, got nil")
			}
		})

		t.Run(tc.name+" empty list", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"code":1,"msg":"ok","list":[]}`))
			}))
			defer srv.Close()
			src := newTestPanHubSource(t, tc.site, srv.URL, nil, srv.Client())
			items, err := src.Fetch(context.Background(), "x")
			if err != nil || len(items) != 0 {
				t.Fatalf("want empty nil error, got items=%v err=%v", items, err)
			}
		})
	}
}
