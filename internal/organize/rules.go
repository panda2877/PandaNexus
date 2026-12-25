package organize

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Condition 是分类规则条件；同一条件内各字段之间为 AND，列表字段内为 OR（命中任一）。
// 空字段 = 不限。
type Condition struct {
	Language []string `json:"language,omitempty"` // zh / en / ja / ko
	Country  []string `json:"country,omitempty"`  // CN / US / JP / KR ...
	Genre    []string `json:"genre,omitempty"`
	YearFrom int      `json:"year_from,omitempty"`
	YearTo   int      `json:"year_to,omitempty"`
}

// Rule 是一条分类规则：条件 → 二级目录。
type Rule struct {
	Name   string    `json:"name"`
	When   Condition `json:"when"`
	Target string    `json:"target"`
}

// RuleSet 是可配置的分类规则表（BR-3 §6）。
type RuleSet struct {
	Rules []Rule `json:"rules"`
}

// Meta 是分类所需的条目元数据（来自 BR-4 的 TMDB 匹配结果）。
type Meta struct {
	Language string
	Country  string
	Genres   []string
	Year     int
}

// DefaultCategory 是规则无一命中时的默认二级目录。
const DefaultCategory = "未分类"

// DefaultRules 返回缺省示例口径（口径待用户校准，规则表可配置，不写死代码）。
func DefaultRules() RuleSet {
	return RuleSet{Rules: []Rule{
		{Name: "日语动画", When: Condition{Language: []string{"ja"}, Genre: []string{"动画", "Animation"}}, Target: "动画"},
		{Name: "华语", When: Condition{Language: []string{"zh"}, Country: []string{"CN", "TW", "HK"}, Genre: []string{"动画", "Animation"}}, Target: "华语动画"},
		{Name: "华语", When: Condition{Language: []string{"zh"}}, Target: "华语"},
		{Name: "日韩", When: Condition{Language: []string{"ja", "ko"}}, Target: "日韩"},
		{Name: "欧美", When: Condition{Language: []string{"en"}, Country: []string{"US", "GB", "CA", "AU", "NZ", "IE"}}, Target: "欧美"},
		{Name: "欧美", When: Condition{Language: []string{"en"}}, Target: "欧美"},
	}}
}

// LoadRules 从 JSON 文件读取分类规则（BR-3 §6 可配置）。
func LoadRules(path string) (RuleSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RuleSet{}, err
	}
	var rs RuleSet
	if err := json.Unmarshal(data, &rs); err != nil {
		return RuleSet{}, fmt.Errorf("organize: 解析规则文件 %s: %w", path, err)
	}
	for i, r := range rs.Rules {
		if r.Target == "" {
			return RuleSet{}, fmt.Errorf("organize: 规则 #%d（%s）缺少 target", i+1, r.Name)
		}
	}
	return rs, nil
}

// Match 判断规则条件是否命中元数据。
func (c Condition) Match(m Meta) bool {
	if len(c.Language) > 0 && !containsFold(c.Language, m.Language) {
		return false
	}
	if len(c.Country) > 0 && !containsFold(c.Country, m.Country) {
		return false
	}
	if len(c.Genre) > 0 {
		hit := false
		for _, g := range m.Genres {
			if containsFold(c.Genre, g) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if c.YearFrom > 0 && m.Year < c.YearFrom {
		return false
	}
	if c.YearTo > 0 && m.Year > c.YearTo {
		return false
	}
	return true
}

func containsFold(list []string, v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), v) {
			return true
		}
	}
	return false
}

// Classify 按规则顺序返回第一个命中的二级目录；都不命中返回 DefaultCategory。
func (rs RuleSet) Classify(m Meta) (target string, matched *Rule) {
	for i := range rs.Rules {
		if rs.Rules[i].When.Match(m) {
			r := rs.Rules[i]
			return r.Target, &r
		}
	}
	return DefaultCategory, nil
}

// DeclaredTargets 返回规则表声明的全部二级目录（去重排序）。
func (rs RuleSet) DeclaredTargets() []string {
	seen := map[string]bool{}
	for _, r := range rs.Rules {
		seen[r.Target] = true
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// CompareCategories 对照「规则声明」与「实际产出目录」（BR-3 §6 对照视图）。
// 返回仅在规则中声明的目录、仅实际产出的目录（含 DefaultCategory 说明）。
func (rs RuleSet) CompareCategories(actual []string) (onlyDeclared, onlyActual []string) {
	declared := map[string]bool{}
	for _, t := range rs.DeclaredTargets() {
		declared[t] = true
	}
	act := map[string]bool{}
	for _, t := range actual {
		act[t] = true
	}
	for t := range declared {
		if !act[t] {
			onlyDeclared = append(onlyDeclared, t)
		}
	}
	for t := range act {
		if !declared[t] {
			onlyActual = append(onlyActual, t)
		}
	}
	sort.Strings(onlyDeclared)
	sort.Strings(onlyActual)
	return onlyDeclared, onlyActual
}
