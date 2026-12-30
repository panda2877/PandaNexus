package httpclient

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestRoutingSendsMatchedHostToProxy 命中路由的域名走代理。
func TestRoutingSendsMatchedHostToProxy(t *testing.T) {
	var proxyHits, directHits int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&directHits, 1)
		_, _ = w.Write([]byte("direct"))
	}))
	defer direct.Close()

	c, err := Routing(proxy.URL, []string{"127.0.0.1"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(direct.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if proxyHits != 1 {
		t.Errorf("命中路由应走代理，代理收到 %d 次", proxyHits)
	}
	if directHits != 0 {
		t.Errorf("命中路由不应直连，直连收到 %d 次", directHits)
	}
}

// TestRoutingLeavesUnmatchedHostDirect 未命中路由的域名直连（墙内流量永远不绕墙外）。
func TestRoutingLeavesUnmatchedHostDirect(t *testing.T) {
	var proxyHits, directHits int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&directHits, 1)
		_, _ = w.Write([]byte("direct"))
	}))
	defer direct.Close()

	c, err := Routing(proxy.URL, []string{"dmhy.org", "nyaa.si"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(direct.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if directHits != 1 {
		t.Errorf("未命中路由应直连，直连收到 %d 次", directHits)
	}
	if proxyHits != 0 {
		t.Errorf("未命中路由不应走代理，代理收到 %d 次", proxyHits)
	}
}

// TestRoutingEmptyProxyGoesDirect 没配代理时整体直连。
func TestRoutingEmptyProxyGoesDirect(t *testing.T) {
	var proxyHits, directHits int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&directHits, 1)
	}))
	defer direct.Close()

	c, err := Routing("", []string{"127.0.0.1"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(direct.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if directHits != 1 || proxyHits != 0 {
		t.Errorf("未配代理应整体直连：直连 %d 代理 %d", directHits, proxyHits)
	}
}

// TestRoutingInvalidProxyErrors 代理地址非法时直接报错——绝不静默直连。
func TestRoutingInvalidProxyErrors(t *testing.T) {
	if _, err := Routing("://bad-url", []string{"dmhy.org"}, time.Second); err == nil {
		t.Fatal("非法代理地址应报错")
	}
	if _, err := Routing("ftp://x", []string{"dmhy.org"}, time.Second); err == nil {
		t.Fatal("不支持的代理协议应报错")
	}
}

// TestDeniedFailsOnlyRoutedHosts 代理配置非法时的兜底：命中路由的请求失败，其余直连。
func TestDeniedFailsOnlyRoutedHosts(t *testing.T) {
	c := Denied("代理地址非法", []string{"dmhy.org"}, 5*time.Second)
	if _, err := c.Get("http://dmhy.org/x"); err == nil {
		t.Error("命中路由的请求应失败")
	}
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer direct.Close()
	resp, err := c.Get(direct.URL + "/x")
	if err != nil {
		t.Fatalf("未命中路由的请求应直连可用: %v", err)
	}
	resp.Body.Close()
}

func TestMatchHost(t *testing.T) {
	routes := []string{"dmhy.org", "nyaa.si"}
	cases := []struct {
		host string
		want bool
	}{
		{"dmhy.org", true},
		{"share.dmhy.org", true},
		{"NYAA.SI", true},
		{"nyaa.si.", false},
		{"notnyaa.si", false},
		{"example.com", false},
		{"", false},
	}
	for _, c := range cases {
		if got := MatchHost(c.host, routes); got != c.want {
			t.Errorf("MatchHost(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}
