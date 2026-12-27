package netdisk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckCookieStateSemantics(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"valid", `{"state":0,"error":"","check_ssd":true,"expire":11,"data":{"expire":11,"link":"http://115.com/lx/","user_id":594267360}}`, true},
		{"invalid", `{"state":1,"code":40101032,"message":"请重新登录","error":"请重新登录","errno":40101032}`, false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(c.body))
		}))
		p := &P115{UA: DefaultUA, HTTP: srv.Client(), PassBase: srv.URL}
		ok, msg, err := p.CheckCookie(context.Background(), "UID=1_A1_x; CID=c; SEID=s; KID=k")
		srv.Close()
		if err != nil {
			t.Fatalf("%s: err=%v", c.name, err)
		}
		if ok != c.want {
			t.Fatalf("%s: got ok=%v msg=%q want %v", c.name, ok, msg, c.want)
		}
	}
}
