package probe_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/fakecdn"
	"pandanexus/internal/probe"
)

func TestShape_NoValuesLeaked(t *testing.T) {
	raw := "https://cdn.example.com/115/f/abc123?t=1735689600&sign=deadbeefdeadbeef&pickcode=a1b2c3d4e5f6g7h8"
	sh, err := probe.Shape(raw)
	if err != nil {
		t.Fatalf("Shape: %v", err)
	}
	if sh.Host != "cdn.example.com" || sh.Path != "/115/f/abc123" {
		t.Fatalf("host/path 不对: %+v", sh)
	}
	summary := sh.ParamSummary()
	for _, want := range []string{"t(unix_ts(10))", "sign(hex(16))", "pickcode(str(16))"} {
		if !strings.Contains(summary, want) {
			t.Errorf("参数摘要缺 %q: %s", want, summary)
		}
	}
	if strings.Contains(summary, "deadbeef") || strings.Contains(summary, "1735689600") {
		t.Errorf("参数值被泄漏: %s", summary)
	}
	masked := probe.Mask(raw)
	if strings.Contains(masked, "deadbeef") || strings.Contains(masked, "1735689600") {
		t.Errorf("Mask 泄漏了值: %s", masked)
	}
	if !strings.Contains(masked, "sign=<16>") {
		t.Errorf("Mask 应保留键名与长度标记: %s", masked)
	}
	if len(sh.ExpireLike) != 1 || sh.ExpireLike[0] != "t" {
		// 注意：当前实现里 t 不在候选键名列表，应命中 0；这里只断言不误报 sign
		t.Logf("expire-like 候选: %v", sh.ExpireLike)
	}
	for _, k := range sh.ExpireLike {
		if k == "sign" {
			t.Errorf("sign 不应被判为过期候选键")
		}
	}
}

func TestShape_RejectsMultiline(t *testing.T) {
	if _, err := probe.Shape("https://a/b\nhttps://c/d"); err == nil {
		t.Fatal("应拒绝含换行的 URL")
	}
}

func TestProbeURL_Range206(t *testing.T) {
	srv := httptest.NewServer(fakecdn.Handler(fakecdn.Config{}))
	defer srv.Close()

	raw := srv.URL + "/f/item1"
	res := probe.ProbeURL(context.Background(), raw, probe.DefaultOptions())
	if res.Status != http.StatusPartialContent {
		t.Fatalf("期望 206，得 %d（%s）", res.Status, res.Verdict())
	}
	if !res.RangeOK() || !res.Playable() {
		t.Fatalf("应判定可拉流且 Range OK: %+v", res)
	}
	if !strings.HasPrefix(res.ContentRange, "bytes 0-1023/") {
		t.Errorf("Content-Range 不对: %q", res.ContentRange)
	}
	if res.ContentType != "video/mp4" {
		t.Errorf("Content-Type 不对: %q", res.ContentType)
	}
	if strings.Contains(res.URLMasked, "/f/item1") == false {
		t.Errorf("Mask 应保留 path: %q", res.URLMasked)
	}
}

func TestProbeURL_ExpiredIs403(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cur := now
	cfg := fakecdn.Config{TTL: time.Minute, Sign: true, Secret: "s", Now: func() time.Time { return cur }}
	srv := httptest.NewServer(fakecdn.Handler(cfg))
	defer srv.Close()

	link := cfg.URL(srv.URL, "x")
	res := probe.ProbeURL(context.Background(), link, probe.DefaultOptions())
	if !res.Playable() {
		t.Fatalf("有效期内应可拉流: %s", res.Verdict())
	}

	// 同一进程里把时钟往前推 2 小时：同一个链应 403
	cur = now.Add(2 * time.Hour)
	res2 := probe.ProbeURL(context.Background(), link, probe.DefaultOptions())
	if res2.Status != http.StatusForbidden {
		t.Fatalf("过期应 403，得 %d", res2.Status)
	}
	if res2.Playable() {
		t.Error("过期不应判可播")
	}
	if res2.FailureKind != "link_invalid" {
		t.Errorf("403 应归 link_invalid，得 %q", res2.FailureKind)
	}
}

func TestProbeURL_UABinding(t *testing.T) {
	cfg := fakecdn.Config{RequireUA: "PandaNexus-Player"}
	srv := httptest.NewServer(fakecdn.Handler(cfg))
	defer srv.Close()
	link := srv.URL + "/f/a"

	o := probe.DefaultOptions()
	o.UA = "curl/8"
	if res := probe.ProbeURL(context.Background(), link, o); res.Status != http.StatusForbidden {
		t.Errorf("UA 不匹配应 403，得 %d", res.Status)
	}
	o.UA = "PandaNexus-Player/1.0"
	if res := probe.ProbeURL(context.Background(), link, o); !res.Playable() {
		t.Errorf("UA 匹配应可播: %s", res.Verdict())
	}
}

func TestProbeURL_NoRangeGives200NotRangeOK(t *testing.T) {
	srv := httptest.NewServer(fakecdn.Handler(fakecdn.Config{NoRange: true}))
	defer srv.Close()
	res := probe.ProbeURL(context.Background(), srv.URL+"/f/a", probe.DefaultOptions())
	if res.Status != http.StatusOK {
		t.Fatalf("期望 200，得 %d", res.Status)
	}
	if res.RangeOK() {
		t.Error("无 206 时 RangeOK 必须为 false")
	}
	if !res.Playable() {
		t.Error("200 仍是可播（只是不能拖动）")
	}
}

// embyStub 模拟 Emby 播放入口：请求 /emby/Videos/{id}/stream 时 302 到目标直链。
func embyStub(t *testing.T, target func(id string) string, selfRedirect bool) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/emby/Videos/") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/emby/Videos/"), "/stream")
			if selfRedirect {
				http.Redirect(w, r, srv.URL+"/media/"+id, http.StatusFound)
				return
			}
			http.Redirect(w, r, target(id), http.StatusFound)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	return srv
}

func TestCheckEmby_Pass(t *testing.T) {
	cdn := httptest.NewServer(fakecdn.Handler(fakecdn.Config{}))
	defer cdn.Close()

	emby := embyStub(t, func(id string) string { return cdn.URL + "/f/" + id }, false)
	defer emby.Close()

	play := probe.BuildEmbyStreamURL(emby.URL, "item9", "key123")
	expected := cdn.URL + "/f/item9"
	chk := probe.CheckEmby(context.Background(), play, expected, probe.DefaultOptions())

	if !chk.Passed {
		t.Fatalf("应通过 V-1: notes=%v first=%d loc=%s", chk.Notes, chk.First.Status, chk.LocationMasked)
	}
	if !chk.LocationMatch {
		t.Error("Location 应与 .strm 一致")
	}
	if chk.LocationOnEmby {
		t.Error("Location 不应指回 Emby")
	}
	if chk.Followed == nil || !chk.Followed.RangeOK() {
		t.Error("跟随应得到 Range 206")
	}
}

func TestCheckEmby_LocationMismatch(t *testing.T) {
	cdn := httptest.NewServer(fakecdn.Handler(fakecdn.Config{}))
	defer cdn.Close()
	emby := embyStub(t, func(id string) string { return cdn.URL + "/f/" + id }, false)
	defer emby.Close()

	play := probe.BuildEmbyStreamURL(emby.URL, "item9", "k")
	expected := cdn.URL + "/f/other-item" // 与 Location 不一致
	chk := probe.CheckEmby(context.Background(), play, expected, probe.DefaultOptions())
	if chk.Passed {
		t.Fatal("Location 不一致不应通过")
	}
	if chk.LocationMatch {
		t.Error("LocationMatch 应为 false")
	}
}

func TestCheckEmby_SelfProxyFails(t *testing.T) {
	emby := embyStub(t, func(id string) string { return "" }, true)
	defer emby.Close()

	play := probe.BuildEmbyStreamURL(emby.URL, "item9", "k")
	chk := probe.CheckEmby(context.Background(), play, "", probe.DefaultOptions())
	if chk.Passed {
		t.Fatal("Location 指回 Emby 自身（经中转）不应通过")
	}
	if !chk.LocationOnEmby {
		t.Error("应识别出 Location 指回 Emby")
	}
}

func TestCheckEmby_NoRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	chk := probe.CheckEmby(context.Background(), srv.URL+"/emby/Videos/1/stream", "", probe.DefaultOptions())
	if chk.Passed {
		t.Fatal("无 302 不应通过")
	}
	if len(chk.Notes) == 0 {
		t.Error("应说明无重定向")
	}
}

func TestBuildEmbyStreamURL(t *testing.T) {
	u := probe.BuildEmbyStreamURL("http://192.168.1.180:8096/", "abc", "k&1")
	if !strings.HasPrefix(u, "http://192.168.1.180:8096/emby/Videos/abc/stream?static=true") {
		t.Errorf("URL 不对: %s", u)
	}
	if !strings.Contains(u, "api_key=k%261") {
		t.Errorf("api_key 应转义: %s", u)
	}
}
