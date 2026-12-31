package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebUIStaticAssets(t *testing.T) {
	s, _ := newTestServer(t)
	for _, tc := range []struct{ path, ct, want string }{
		{"/static/app.css", "text/css", "--primary: #EA580C"},
		{"/static/app.js", "text/javascript", "data-confirm"},
		{"/static/favicon.svg", "image/svg+xml", "<svg"},
	} {
		path, ct, want := tc.path, tc.ct, tc.want
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s code=%d", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); !strings.Contains(got, ct) {
			t.Errorf("%s content-type=%s", path, got)
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s missing %q", path, want)
		}
	}
}

func TestWebUIOverridesHealthy(t *testing.T) {
	expected := []string{
		"login", "home", "search", "sources", "history", "transfers", "organize", "metadata",
		"library", "proxy", "health", "capacity", "onboard", "reports", "snapshots", "netdisk",
	}
	if len(uiOverrideTpls) != len(expected) {
		t.Fatalf("expected %d override templates, got %d", len(expected), len(uiOverrideTpls))
	}
	for _, name := range expected {
		if uiOverrideTpls[name] == nil {
			t.Fatalf("missing page template %s", name)
		}
	}
	for name, tpl := range uiOverrideTpls {
		if tpl == nil {
			t.Fatalf("nil override template %s", name)
		}
	}
	s, _ := newTestServer(t)
	do := login(t, s)
	for _, path := range []string{"/", "/login", "/static/app.css"} {
		rec := do(http.MethodGet, path)
		body := rec.Body.String()
		if strings.Contains(body, "ZgotmplZ") || strings.Contains(body, "%!") {
			t.Errorf("%s contains template artifact", path)
		}
	}
	rec := do(http.MethodGet, "/")
	body := rec.Body.String()
	for _, want := range []string{`href="/static/app.css"`, `href="/netdisk"`, "SIGNAL BUS", "BYPASS"} {
		if !strings.Contains(body, want) {
			t.Errorf("home missing %q", want)
		}
	}
}
