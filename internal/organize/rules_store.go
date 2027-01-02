package organize

import (
	"encoding/json"
	"fmt"
	"strings"

	"pandanexus/internal/store"
)

// ValidateRuleSet 校验规则表：每条规则必须有 target；条件为空视为非法（会命中一切）。
func ValidateRuleSet(rs RuleSet) error {
	for i, r := range rs.Rules {
		if strings.TrimSpace(r.Target) == "" {
			return fmt.Errorf("organize: 规则 #%d（%s）缺少 target", i+1, r.Name)
		}
		c := r.When
		if len(c.Kind) == 0 && len(c.Language) == 0 && len(c.Country) == 0 && len(c.Genre) == 0 && c.YearFrom == 0 && c.YearTo == 0 {
			return fmt.Errorf("organize: 规则 #%d（%s）条件为空，会命中全部条目", i+1, r.Name)
		}
		if c.YearFrom > 0 && c.YearTo > 0 && c.YearFrom > c.YearTo {
			return fmt.Errorf("organize: 规则 #%d（%s）year_from > year_to", i+1, r.Name)
		}
	}
	return nil
}

// ruleSetFromRecords 把 DB 记录还原成 RuleSet（按 seq 顺序，只含 enabled 规则）。
func ruleSetFromRecords(recs []store.OrganizeRuleRecord) (RuleSet, error) {
	var rs RuleSet
	for _, rec := range recs {
		if !rec.Enabled {
			continue
		}
		var cond Condition
		when := strings.TrimSpace(rec.WhenJSON)
		if when == "" {
			when = "{}"
		}
		if err := json.Unmarshal([]byte(when), &cond); err != nil {
			return RuleSet{}, fmt.Errorf("organize: 解析规则 %q 条件失败: %w", rec.Name, err)
		}
		rs.Rules = append(rs.Rules, Rule{Name: rec.Name, When: cond, Target: rec.Target})
	}
	return rs, nil
}

// recordsFromRules 把 RuleSet 转成 DB 记录（seq 即顺序）。
func recordsFromRules(rs RuleSet) []store.OrganizeRuleRecord {
	out := make([]store.OrganizeRuleRecord, 0, len(rs.Rules))
	for i, r := range rs.Rules {
		wj, _ := json.Marshal(r.When)
		out = append(out, store.OrganizeRuleRecord{
			Seq: i, Name: r.Name, WhenJSON: string(wj), Target: r.Target, Enabled: true,
		})
	}
	return out
}
