package organize

import (
	"context"
	"strings"
	"testing"

	"pandanexus/internal/store"
)

// TestValidateRuleSetAcceptsDefaultRulesAndKindOnly 回归 BUG-QA-01：
// 默认规则集（含仅含 Kind 的「外语电影」规则）必须能通过校验并原样 SetRules 保存，
// 而真正的全空 Condition{} 仍应拒绝。
func TestValidateRuleSetAcceptsDefaultRulesAndKindOnly(t *testing.T) {
	def := DefaultRules()
	if err := ValidateRuleSet(def); err != nil {
		t.Fatalf("默认规则集 DefaultRules 不应被校验拒绝: %v", err)
	}
	kindOnly := RuleSet{Rules: []Rule{{Name: "仅类型规则", When: Condition{Kind: []string{"movie"}}, Target: "电影"}}}
	if err := ValidateRuleSet(kindOnly); err != nil {
		t.Fatalf("仅含 Kind 的规则应合法: %v", err)
	}
	for _, tc := range []struct {
		name string
		rs   RuleSet
		want string
	}{
		{"全空条件", RuleSet{Rules: []Rule{{Name: "空规则", When: Condition{}, Target: "某类"}}}, "条件为空"},
		{"缺少target", RuleSet{Rules: []Rule{{Name: "无目标", When: Condition{Kind: []string{"movie"}}, Target: " "}}}, "缺少 target"},
		{"年份倒挂", RuleSet{Rules: []Rule{{Name: "年份", When: Condition{YearFrom: 2024, YearTo: 2020}, Target: "某类"}}}, "year_from > year_to"},
	} {
		err := ValidateRuleSet(tc.rs)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s 应返回包含 %q 的错误，得到 %v", tc.name, tc.want, err)
		}
	}

	st, err := store.Open(t.TempDir() + "/rules.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, nil, nil, Config{})
	if err := svc.SetRules(context.Background(), def); err != nil {
		t.Fatalf("SetRules 默认规则集失败: %v", err)
	}
	got := svc.Rules(context.Background())
	if len(got.Rules) != len(def.Rules) {
		t.Fatalf("保存后规则数=%d want %d", len(got.Rules), len(def.Rules))
	}
}
