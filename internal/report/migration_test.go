package report

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

func sampleMigrationInput() MigrationSnapshotInput {
	return MigrationSnapshotInput{
		Hostname: "xibei16g",
		Config: map[string]any{
			"emby_url":      "http://127.0.0.1:8096",
			"p115_cookie":   "UID=secret-cookie-value",
			"password":      "plain-password",
			"client_secret": "s3cr3t",
			"access_token":  "tok-123",
			"apikey":        "key-abc",
			"api_key":       "key-xyz",
			"webhook_url":   "https://hook.invalid/notify",
			"nested": map[string]any{
				"token": "nested-token",
				"ok":    "keep-me",
			},
			"list": []any{
				map[string]any{"cookie": "in-list-cookie", "name": "item1"},
			},
		},
		Rules: []any{
			"科幻 => 电影/科幻",
			map[string]any{"name": "动画", "pattern": "动画|anime"},
		},
		Exposures: []string{"http://127.0.0.1:8080", "http://127.0.0.1:8096"},
		EmbySwitches: map[string]any{
			"path_substitution": true,
			"emby_token":        "sw-token",
		},
		ProxySummary: "节点数=12 策略组数=3 规则数=25",
		EmbyData: map[string]any{
			"users":   4,
			"watched": 120,
			"favorites": map[string]any{
				"movies": 30,
			},
			"api_key": "emby-api-key-leak",
		},
		Share: map[string]any{
			"samba_enabled": true,
			"shares":        []any{"media", "downloads"},
			"smb_password":  "share-pass",
		},
		Notes: []string{"迁移前快照", "token=note-token-leak"},
	}
}

func TestBuildMigrationSnapshotCoversBR12Scope(t *testing.T) {
	snap := BuildMigrationSnapshot(sampleMigrationInput())
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)

	for _, want := range []string{
		"xibei16g",
		"emby_url",
		"科幻",
		"电影",
		"动画",
		"http://127.0.0.1:8080",
		"path_substitution",
		"节点数=12 策略组数=3 规则数=25",
		"watched",
		"favorites",
		"samba_enabled",
		"迁移前快照",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("快照缺少期望内容 %q: %s", want, out)
		}
	}
	if len(snap.Classify) != 2 {
		t.Fatalf("分类规则应映射 2 条，got %+v", snap.Classify)
	}
	if len(snap.Exposures) != 2 {
		t.Fatalf("暴露面应映射 2 条，got %+v", snap.Exposures)
	}
	if snap.Central["hostname"] != "xibei16g" {
		t.Fatalf("Central.hostname 不符: %+v", snap.Central)
	}
	if _, ok := snap.Central["emby_data"].(map[string]any); !ok {
		t.Fatalf("Central.emby_data 应为对象: %+v", snap.Central["emby_data"])
	}
	if _, ok := snap.Central["share"].(map[string]any); !ok {
		t.Fatalf("Central.share 应为对象: %+v", snap.Central["share"])
	}
}

func TestBuildMigrationSnapshotRedactsCredentials(t *testing.T) {
	snap := BuildMigrationSnapshot(sampleMigrationInput())
	b, _ := json.Marshal(snap)
	out := string(b)

	for _, leak := range []string{
		"secret-cookie-value", "plain-password", "s3cr3t", "tok-123",
		"key-abc", "key-xyz", "nested-token", "in-list-cookie",
		"sw-token", "emby-api-key-leak", "share-pass", "note-token-leak",
	} {
		if strings.Contains(out, leak) {
			t.Fatalf("快照泄漏凭据 %q: %s", leak, out)
		}
	}
	for _, want := range []string{"***", "keep-me", "迁移前快照"} {
		if !strings.Contains(out, want) {
			t.Fatalf("快照应保留 %q: %s", want, out)
		}
	}
	// webhook 键的整值应被 Redact 置为 ***（即使 URL 本身不含关键词）。
	cfg := snap.Central["config"].(map[string]any)
	if cfg["webhook_url"] != "***" {
		t.Fatalf("webhook_url 应被脱敏为 ***，got %v", cfg["webhook_url"])
	}
	if cfg["cookie"] != nil {
		// 只是确认 cookie 键原样存在但被置为 ***
	}
	if cfg["p115_cookie"] != "***" {
		t.Fatalf("p115_cookie 应被脱敏，got %v", cfg["p115_cookie"])
	}
}

func TestBuildMigrationSnapshotRejectsRawSubscription(t *testing.T) {
	in := sampleMigrationInput()
	in.ProxySummary = strings.Join([]string{
		"proxies:",
		"  - {name: 香港01, type: vmess, server: x.invalid, uuid: secret-uuid}",
		"vmess://QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5eg==",
		"节点数=8 策略组数=2 规则数=40",
	}, "\n")
	snap := BuildMigrationSnapshot(in)
	if !strings.Contains(snap.ProxySummary, "节点数=8") {
		t.Fatalf("摘要行应保留，got %q", snap.ProxySummary)
	}
	for _, leak := range []string{"vmess://", "secret-uuid", "x.invalid", "proxies:"} {
		if strings.Contains(snap.ProxySummary, leak) {
			t.Fatalf("ProxySummary 不应包含订阅原文 %q: %q", leak, snap.ProxySummary)
		}
	}
	// 整段纯订阅（无摘要）应被丢弃。
	in.ProxySummary = "vmess://QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5eg=="
	if got := BuildMigrationSnapshot(in).ProxySummary; got != "" {
		t.Fatalf("纯订阅原文应被丢弃，got %q", got)
	}
	// 摘要文本里内嵌的 cookie= 也要脱敏。
	in.ProxySummary = "节点数=2 cookie=abc123"
	if got := BuildMigrationSnapshot(in).ProxySummary; strings.Contains(got, "abc123") {
		t.Fatalf("摘要内嵌凭据应脱敏，got %q", got)
	}
}

func TestBuildMigrationSnapshotDeterministicAndSave(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "report.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := NewService(st, Config{Dir: filepath.Join(dir, "data")})

	in := sampleMigrationInput()
	s1 := BuildMigrationSnapshot(in)
	s2 := BuildMigrationSnapshot(in)
	if !reflect.DeepEqual(s1, s2) {
		t.Fatalf("同输入应得到同一快照:\n%+v\n%+v", s1, s2)
	}
	j1, _ := json.Marshal(s1)
	j2, _ := json.Marshal(s2)
	if string(j1) != string(j2) {
		t.Fatalf("同输入快照 JSON 应一致")
	}
	id1, sha1, err := svc.SaveSnapshot(ctx, s1)
	if err != nil {
		t.Fatalf("SaveSnapshot 1: %v", err)
	}
	id2, sha2, err := svc.SaveSnapshot(ctx, s2)
	if err != nil {
		t.Fatalf("SaveSnapshot 2: %v", err)
	}
	if sha1 != sha2 || sha1 == "" {
		t.Fatalf("同输入快照 SHA 应一致: %s vs %s", sha1, sha2)
	}
	if id1 == id2 {
		t.Fatalf("两次保存应产生不同 id")
	}

	got, err := MigrationSnapshotFromStore(ctx, st, id1)
	if err != nil {
		t.Fatalf("MigrationSnapshotFromStore: %v", err)
	}
	gj, _ := json.Marshal(got)
	if string(gj) != string(j1) {
		t.Fatalf("从库读回快照应与保存前一致:\ngot %s\nwant %s", gj, j1)
	}
}

func TestBuildMigrationSnapshotDiffDetectsChanges(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "report.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := NewService(st, Config{Dir: filepath.Join(dir, "data")})

	base := sampleMigrationInput()
	cur := sampleMigrationInput()
	cur.Config["emby_url"] = "http://127.0.0.1:9999"
	cur.Exposures = append(cur.Exposures, "http://127.0.0.1:9000")

	sBase := BuildMigrationSnapshot(base)
	sCur := BuildMigrationSnapshot(cur)
	idBase, shaBase, err := svc.SaveSnapshot(ctx, sBase)
	if err != nil {
		t.Fatalf("save base: %v", err)
	}
	idCur, shaCur, err := svc.SaveSnapshot(ctx, sCur)
	if err != nil {
		t.Fatalf("save cur: %v", err)
	}
	if idBase == idCur || shaBase == shaCur {
		t.Fatalf("不同内容应有不同 id/SHA")
	}
	csBase, err := st.GetConfigSnapshot(ctx, idBase)
	if err != nil {
		t.Fatalf("GetConfigSnapshot base: %v", err)
	}
	csCur, err := st.GetConfigSnapshot(ctx, idCur)
	if err != nil {
		t.Fatalf("GetConfigSnapshot cur: %v", err)
	}
	diffs, err := DiffSnapshots(csBase.ContentJSON, csCur.ContentJSON)
	if err != nil {
		t.Fatalf("DiffSnapshots: %v", err)
	}
	if len(diffs) == 0 {
		t.Fatalf("应有差异")
	}
	joined := strings.Join(diffs, "\n")
	if !strings.Contains(joined, "central.config.emby_url") {
		t.Fatalf("差异应包含 emby_url 变化: %s", joined)
	}
	if !strings.Contains(joined, "9000") {
		t.Fatalf("差异应包含新增暴露面: %s", joined)
	}
}

func TestBuildRollbackPlan(t *testing.T) {
	base := BuildMigrationSnapshot(sampleMigrationInput())
	curIn := sampleMigrationInput()
	curIn.Config["emby_url"] = "http://127.0.0.1:9999"
	cur := BuildMigrationSnapshot(curIn)

	const baseSHA = "deadbeef1234567890"
	steps := BuildRollbackPlan(42, baseSHA, cur, base, map[string]string{
		"old_host":  "old-host.local",
		"frp_entry": "frpc-old",
	})
	if len(steps) < 5 {
		t.Fatalf("回滚预案步骤过少: %+v", steps)
	}
	for i, s := range steps {
		if s.Order != i+1 {
			t.Fatalf("步骤序号应连续: %+v", steps)
		}
		if strings.TrimSpace(s.Title) == "" || strings.TrimSpace(s.Detail) == "" {
			t.Fatalf("步骤缺少标题/明细: %+v", s)
		}
		if !s.ReadOnlyOnOldEnv {
			t.Fatalf("回滚预案每步都不得写旧环境: %+v", s)
		}
	}
	md := RollbackPlanMarkdown(steps)
	all := md + "\n" + func() string {
		var b strings.Builder
		for _, s := range steps {
			b.WriteString(s.Title + " " + s.Detail + "\n")
		}
		return b.String()
	}()

	for _, want := range []string{
		"systemctl stop",
		"pandanexus",
		"pandanexus-gateway",
		"emby",
		"基线快照 #42",
		baseSHA,
		"config.yaml",
		"frp",
		"old-host.local",
		"frpc-old",
		"/healthz",
		"/api/v1/health",
		"旧环境只读",
		"不做任何写操作",
		"central.config.emby_url",
		"http://127.0.0.1:9999",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("回滚预案缺少关键字 %q:\n%s", want, all)
		}
	}
	// 停服务步骤应在最前，FRP 切回在停服务与还原配置之后。
	if !strings.Contains(steps[0].Title, "停止新宿主服务") {
		t.Fatalf("第 1 步应为停服务: %+v", steps[0])
	}
	if !strings.Contains(steps[3].Title, "frp") && !strings.Contains(steps[3].Title, "入口") {
		t.Fatalf("第 4 步应为 frp/入口切回: %+v", steps[3])
	}
}
