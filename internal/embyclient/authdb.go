// authdb.go 从 Emby 的 authentication.db 里取回中枢自持的 API Key。
//
// 口径见 deploy/README.md「Emby API Key 口径」与 docs/tech/br-08-emby-api-probe.md §1.1：
// Emby 配置目录 data/authentication.db 的 Tokens_2 表，AppName='PandaNexus' 且 IsActive=1
// 的那一行，token 为 32 位十六进制。
//
// 安全：只读打开（mode=ro&immutable=1）；错误信息里绝不包含 key 本身，也不写日志。
package embyclient

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// authDBKeyAppName 是中枢自持 API Key 的 AppName。
const authDBKeyAppName = "PandaNexus"

// ReadApiKeyFromAuthDB 从 Emby 的 authentication.db 取回 PandaNexus 的 API Key。
//
// 行为：
//   - 库文件必须存在（不会创建新库）；只读打开；
//   - 用 PRAGMA table_info(Tokens_2) 探测列名，值列容忍 Value / Token / AccessToken；
//   - 过滤 AppName='PandaNexus' 且 IsActive=1；多行时按 Id DESC 取最新一条
//     （无 Id 列且多行则报错要求人工确认）；
//   - 返回 trim 后的 key；任何错误文本都不含 key 值。
func ReadApiKeyFromAuthDB(authDBPath string) (string, error) {
	authDBPath = strings.TrimSpace(authDBPath)
	if authDBPath == "" {
		return "", fmt.Errorf("embyclient: authentication.db 路径为空")
	}
	abs, err := filepath.Abs(authDBPath)
	if err != nil {
		return "", fmt.Errorf("embyclient: 解析 authentication.db 路径失败: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("embyclient: authentication.db 不存在: %s", abs)
		}
		return "", fmt.Errorf("embyclient: 读取 authentication.db 失败: %w", err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("embyclient: authentication.db 路径是目录: %s", abs)
	}

	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return "", fmt.Errorf("embyclient: 打开 authentication.db 失败: %w", err)
	}
	defer db.Close()
	if err := db.PingContext(context.Background()); err != nil {
		return "", fmt.Errorf("embyclient: 连接 authentication.db 失败: %w", err)
	}

	cols, err := tableColumns(db, "Tokens_2")
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("embyclient: authentication.db 中没有 Tokens_2 表")
	}
	valueCol := findColumn(cols, "Value", "Token", "AccessToken")
	if valueCol == "" {
		return "", fmt.Errorf("embyclient: Tokens_2 表缺少 token 值列（Value/Token/AccessToken），现有列: %s", strings.Join(cols, ", "))
	}
	appCol := findColumn(cols, "AppName")
	if appCol == "" {
		return "", fmt.Errorf("embyclient: Tokens_2 表缺少 AppName 列，现有列: %s", strings.Join(cols, ", "))
	}
	activeCol := findColumn(cols, "IsActive")
	if activeCol == "" {
		return "", fmt.Errorf("embyclient: Tokens_2 表缺少 IsActive 列，现有列: %s", strings.Join(cols, ", "))
	}
	idCol := findColumn(cols, "Id")

	q := fmt.Sprintf(
		`SELECT %s FROM "Tokens_2" WHERE %s = ? AND (%s = 1 OR lower(CAST(%s AS TEXT)) IN ('1','true'))`,
		quoteIdent(valueCol), quoteIdent(appCol), quoteIdent(activeCol), quoteIdent(activeCol),
	)
	if idCol != "" {
		q += " ORDER BY " + quoteIdent(idCol) + " DESC"
	}
	rows, err := db.QueryContext(context.Background(), q, authDBKeyAppName)
	if err != nil {
		return "", fmt.Errorf("embyclient: 查询 Tokens_2 失败: %w", err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return "", fmt.Errorf("embyclient: 读取 Tokens_2 行失败: %w", err)
		}
		if raw.Valid {
			if k := strings.TrimSpace(raw.String); k != "" {
				keys = append(keys, k)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("embyclient: 遍历 Tokens_2 失败: %w", err)
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("embyclient: authentication.db 的 Tokens_2 中没有 AppName=%s 且 IsActive=1 的有效令牌", authDBKeyAppName)
	}
	if len(keys) > 1 && idCol == "" {
		return "", fmt.Errorf("embyclient: authentication.db 的 Tokens_2 中存在 %d 条 AppName=%s 的有效令牌且无 Id 列，无法判定最新一条，请人工核对", len(keys), authDBKeyAppName)
	}
	// 有 Id 时已按 Id DESC 排序，取第一条即最新；无 Id 时只剩一条。
	return keys[0], nil
}

// tableColumns 用 PRAGMA table_info 探测表列名（按定义顺序）；表不存在返回空切片。
// 表名只接受内部常量，避免拼接注入。
func tableColumns(db *sql.DB, table string) ([]string, error) {
	if table != "Tokens_2" {
		return nil, fmt.Errorf("embyclient: 不支持的表名")
	}
	rows, err := db.Query(`PRAGMA table_info(Tokens_2)`)
	if err != nil {
		return nil, fmt.Errorf("embyclient: 探测 Tokens_2 表结构失败: %w", err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, fmt.Errorf("embyclient: 解析 Tokens_2 表结构失败: %w", err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embyclient: 读取 Tokens_2 表结构失败: %w", err)
	}
	return cols, nil
}

// findColumn 在列名列表里按大小写不敏感匹配候选名，返回真实列名（找不到返回空串）。
func findColumn(cols []string, candidates ...string) string {
	for _, c := range candidates {
		for _, got := range cols {
			if strings.EqualFold(got, c) {
				return got
			}
		}
	}
	return ""
}

// quoteIdent 用双引号包住 SQLite 标识符，内部双引号翻倍。
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
