package server

import (
	"net/http/httptest"
	"testing"
)

func TestBuildShellVersionShortNotTruncatingDev(t *testing.T) {
	s, _ := newTestServer(t)
	s.version = "0.0.1-dev"
	r := httptest.NewRequest("GET", "/", nil)
	sh := s.buildShell(r)
	if sh.VersionShort != "0.0.1-dev" {
		t.Fatalf("VersionShort truncated dev tag: %q", sh.VersionShort)
	}
	s.version = "abcdef0123456789"
	sh2 := s.buildShell(r)
	if len(sh2.VersionShort) != 12 {
		t.Fatalf("long sha should truncate to 12: %q", sh2.VersionShort)
	}
}
