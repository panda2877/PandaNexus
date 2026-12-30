package organize

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

func newRulesStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "rules.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRulesExportImportRoundTrip(t *testing.T) {
	ctx := context.Background()
	st1 := newRulesStore(t)
	want := DefaultRules()

	n, err := ImportRules(ctx, st1, want)
	if err != nil {
		t.Fatalf("ImportRules: %v", err)
	}
	if n != len(want.Rules) {
		t.Fatalf("写入条数 = %d, want %d", n, len(want.Rules))
	}
	count, err := st1.CountOrganizeRules(ctx)
	if err != nil || count != len(want.Rules) {
		t.Fatalf("CountOrganizeRules = %d, err=%v", count, err)
	}

	exported, err := ExportRules(ctx, st1)
	if err != nil {
		t.Fatalf("ExportRules: %v", err)
	}
	if !reflect.DeepEqual(exported, want) {
		t.Fatalf("导出规则与导入不一致:\ngot=%+v\nwant=%+v", exported, want)
	}

	// 原子写 JSON → LoadRules 校验通过，格式 2 空格缩进 + 末尾换行。
	dir := t.TempDir()
	file := filepath.Join(dir, "rules.json")
	if err := WriteRulesFile(file, exported); err != nil {
		t.Fatalf("WriteRulesFile: %v", err)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("规则文件应以换行结尾: %q", string(raw))
	}
	if !strings.Contains(string(raw), "\n  \"rules\"") {
		t.Fatalf("规则文件应为 2 空格缩进: %s", string(raw))
	}
	if leftover, _ := filepath.Glob(filepath.Join(dir, ".*.tmp")); len(leftover) != 0 {
		t.Fatalf("原子写不应遗留临时文件: %v", leftover)
	}
	loaded, err := LoadRules(file)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if !reflect.DeepEqual(loaded, exported) {
		t.Fatalf("LoadRules 结果与导出不一致: got=%+v want=%+v", loaded, exported)
	}

	// 导入另一空库后再次导出，语义应与首次导出相等。
	st2 := newRulesStore(t)
	if n, err := ImportRules(ctx, st2, loaded); err != nil || n != len(want.Rules) {
		t.Fatalf("第二次 ImportRules: n=%d err=%v", n, err)
	}
	exported2, err := ExportRules(ctx, st2)
	if err != nil {
		t.Fatalf("第二次 ExportRules: %v", err)
	}
	if !reflect.DeepEqual(exported2, exported) {
		t.Fatalf("roundtrip 后导出不一致:\ngot=%+v\nwant=%+v", exported2, exported)
	}
}

func TestImportRulesIdempotent(t *testing.T) {
	ctx := context.Background()
	st := newRulesStore(t)
	rs := DefaultRules()

	if _, err := ImportRules(ctx, st, rs); err != nil {
		t.Fatalf("首次导入: %v", err)
	}
	if _, err := ImportRules(ctx, st, rs); err != nil {
		t.Fatalf("重复导入: %v", err)
	}

	recs, err := st.ListOrganizeRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != len(rs.Rules) {
		t.Fatalf("重复导入后行数 = %d, want %d", len(recs), len(rs.Rules))
	}
	exported, err := ExportRules(ctx, st)
	if err != nil {
		t.Fatalf("ExportRules: %v", err)
	}
	if !reflect.DeepEqual(exported, rs) {
		t.Fatalf("重复导入后导出不一致: got=%+v want=%+v", exported, rs)
	}

	// 导入更小规则集应幂等替换，不残留旧规则。
	small := RuleSet{Rules: []Rule{{Name: "仅电影", When: Condition{Kind: []string{"movie"}}, Target: "电影"}}}
	if n, err := ImportRules(ctx, st, small); err != nil || n != 1 {
		t.Fatalf("导入小规则集: n=%d err=%v", n, err)
	}
	count, err := st.CountOrganizeRules(ctx)
	if err != nil || count != 1 {
		t.Fatalf("替换后行数 = %d, err=%v, want 1", count, err)
	}
}

func TestRulesExportImportErrors(t *testing.T) {
	ctx := context.Background()

	// 空表导出报错。
	emptyStore := newRulesStore(t)
	if _, err := ExportRules(ctx, emptyStore); err == nil {
		t.Fatalf("空表 ExportRules 应报错")
	}

	// 空规则集导入报错。
	if _, err := ImportRules(ctx, emptyStore, RuleSet{}); err == nil {
		t.Fatalf("空规则集 ImportRules 应报错")
	}

	// 非法规则：缺 target、条件为空、年份区间反了。
	badSets := []RuleSet{
		{Rules: []Rule{{Name: "缺target", When: Condition{Language: []string{"zh"}}}}},
		{Rules: []Rule{{Name: "空条件", Target: "未分类"}}},
		{Rules: []Rule{{Name: "年份反了", When: Condition{Kind: []string{"movie"}, YearFrom: 2025, YearTo: 2020}, Target: "电影"}}},
	}
	for _, rs := range badSets {
		if _, err := ImportRules(ctx, emptyStore, rs); err == nil {
			t.Errorf("非法规则应报错: %+v", rs)
		}
	}
	if count, err := emptyStore.CountOrganizeRules(ctx); err != nil || count != 0 {
		t.Fatalf("非法导入不应写入任何行: count=%d err=%v", count, err)
	}

	// 空路径写文件报错；非法目录不会留下目标文件。
	if err := WriteRulesFile("", DefaultRules()); err == nil {
		t.Fatalf("空路径 WriteRulesFile 应报错")
	}
}
