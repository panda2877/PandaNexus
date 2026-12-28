package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDefaultsAndRedact(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("server:\n  addr: 0.0.0.0:9000\nnetdisk:\n  p115_cookie: SECRET115\n  quark_cookie: SECRETQ\ntmdb:\n  api_key: SECRETTMDB\nemby:\n  api_key: SECRETEMBY\nproxy:\n  url: http://u:p@127.0.0.1:7890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Server.Addr != "0.0.0.0:9000" {
		t.Errorf("addr = %q", c.Server.Addr)
	}
	if c.Data.Dir != "/opt/pandanexus/data" || c.Media.Root != "/opt/pandanexus/media" {
		t.Errorf("defaults not applied: %+v %+v", c.Data, c.Media)
	}
	if c.Organize.Threshold != 0.5 || c.TMDB.FallbackLang != "en-US" {
		t.Errorf("defaults: %+v %+v", c.Organize, c.TMDB)
	}
	r := c.Redacted()
	for _, s := range []string{r.Netdisk.P115Cookie, r.Netdisk.QuarkCookie, r.TMDB.APIKey, r.Emby.APIKey, r.Proxy.URL} {
		if s != "***" {
			t.Errorf("not redacted: %q", s)
		}
	}
	if c.Netdisk.P115Cookie != "SECRET115" {
		t.Errorf("original mutated")
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	c.Server.Addr = "not-an-addr"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "server.addr") {
		t.Errorf("want addr error, got %v", err)
	}
	c = Default()
	c.Media.Root = ""
	if err := c.Validate(); err == nil {
		t.Errorf("want media.root error")
	}
	// 未知字段或空文件：空文件应当能套默认
	dir := t.TempDir()
	p := filepath.Join(dir, "empty.yaml")
	_ = os.WriteFile(p, nil, 0o600)
	cc, err := Load(p)
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if cc.Server.Addr == "" || cc.DBPath() == "" {
		t.Errorf("empty config defaults missing")
	}
}

func TestEnsureDirs(t *testing.T) {
	c := Default()
	c.Data.Dir = filepath.Join(t.TempDir(), "data")
	c.Media.Root = filepath.Join(t.TempDir(), "media")
	if err := c.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{c.Data.Dir, c.RawDir(), c.ReportsDir(), c.Media.Root} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("dir missing: %s", d)
		}
	}
}

func TestP115OrganizeCIDDefaultAndLoad(t *testing.T) {
	if c := Default(); c.Netdisk.P115OrganizeCID != "0" {
		t.Fatalf("默认 p115_organize_cid 应为 0，得到 %q", c.Netdisk.P115OrganizeCID)
	}
	// 显式配置
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("netdisk:\n  p115_organize_cid: \"123456\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Netdisk.P115OrganizeCID != "123456" {
		t.Fatalf("p115_organize_cid 未加载: %q", c.Netdisk.P115OrganizeCID)
	}
	// 空值回退默认 "0"
	var c2 Config
	c2.ApplyDefaults()
	if c2.Netdisk.P115OrganizeCID != "0" {
		t.Fatalf("空值应回退 0，得到 %q", c2.Netdisk.P115OrganizeCID)
	}
}
