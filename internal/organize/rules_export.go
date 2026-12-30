package organize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"pandanexus/internal/store"
)

// ExportRules 从 organize_rule 表导出当前启用规则（按 seq 顺序），结构与 LoadRules 接受的
// JSON 一致（RuleSet）。空表（或没有任何启用规则）返回明确错误，避免把空配置误导出覆盖线上规则。
func ExportRules(ctx context.Context, st *store.Store) (RuleSet, error) {
	if st == nil {
		return RuleSet{}, errors.New("organize: store 不能为空")
	}
	recs, err := st.ListOrganizeRules(ctx)
	if err != nil {
		return RuleSet{}, fmt.Errorf("organize: 读取分类规则失败: %w", err)
	}
	rs, err := ruleSetFromRecords(recs)
	if err != nil {
		return RuleSet{}, err
	}
	if len(rs.Rules) == 0 {
		return RuleSet{}, errors.New("organize: 规则表为空，无可导出规则")
	}
	if err := validateRuleSetForImport(rs); err != nil {
		return RuleSet{}, fmt.Errorf("organize: 数据库中的规则表非法: %w", err)
	}
	return rs, nil
}

// WriteRulesFile 原子写入规则 JSON：同目录临时文件 + fsync + rename，权限 0644，
// 2 空格缩进、末尾换行；失败不留下半截目标文件。
func WriteRulesFile(path string, rs RuleSet) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("organize: 规则文件路径不能为空")
	}
	data, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return fmt.Errorf("organize: 序列化规则失败: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("organize: 创建规则目录 %s 失败: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("organize: 创建临时规则文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return fmt.Errorf("organize: 设置临时规则文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("organize: 写临时规则文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("organize: fsync 临时规则文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("organize: 关闭临时规则文件失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("organize: 原子替换规则文件失败: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// ImportRules 校验规则表后幂等写入 organize_rule，返回写入条数。
//
// organize_rule 没有业务唯一键（允许同名/同 target 规则按 seq 排序），因此通过现有
// ReplaceOrganizeRules 在事务内全量替换实现幂等：重复导入同一规则集不会产生重复行，
// 行数恒等于 len(rs.Rules)。
func ImportRules(ctx context.Context, st *store.Store, rs RuleSet) (int, error) {
	if st == nil {
		return 0, errors.New("organize: store 不能为空")
	}
	if err := validateRuleSetForImport(rs); err != nil {
		return 0, err
	}
	if err := st.ReplaceOrganizeRules(ctx, recordsFromRules(rs)); err != nil {
		return 0, fmt.Errorf("organize: 写入分类规则失败: %w", err)
	}
	return len(rs.Rules), nil
}

// validateRuleSetForImport 复用 ValidateRuleSet 校验 target / 条件非空 / 年份区间。
// 说明：现有 ValidateRuleSet 的「条件为空」判断未计入 Kind（rules_store.go），会把
// 合法的仅 kind 规则（如 deploy/rules.json 的「外语电影」）误判为空；这里对仅含 Kind 的
// 规则单独补充 target 与年份检查，其余规则仍交由 ValidateRuleSet。
func validateRuleSetForImport(rs RuleSet) error {
	if len(rs.Rules) == 0 {
		return errors.New("organize: 规则集为空")
	}
	for i, r := range rs.Rules {
		c := r.When
		hasOther := len(c.Language) > 0 || len(c.Country) > 0 || len(c.Genre) > 0 || c.YearFrom > 0 || c.YearTo > 0
		hasKind := len(c.Kind) > 0
		if !hasKind && !hasOther {
			return fmt.Errorf("organize: 规则 #%d（%s）条件为空，会命中全部条目", i+1, r.Name)
		}
		if hasOther {
			if err := ValidateRuleSet(RuleSet{Rules: []Rule{r}}); err != nil {
				return err
			}
			continue
		}
		// 仅 Kind 条件：ValidateRuleSet 会误判为空，这里补齐同等检查。
		if strings.TrimSpace(r.Target) == "" {
			return fmt.Errorf("organize: 规则 #%d（%s）缺少 target", i+1, r.Name)
		}
		if c.YearFrom > 0 && c.YearTo > 0 && c.YearFrom > c.YearTo {
			return fmt.Errorf("organize: 规则 #%d（%s）year_from > year_to", i+1, r.Name)
		}
	}
	return nil
}
