package embyclient

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// makeAuthDB 创建临时 sqlite 夹具库并建表。
func makeAuthDB(t *testing.T, ddl string, inserts ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "authentication.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	defer db.Close()
	if ddl != "" {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("exec ddl: %v", err)
		}
	}
	for _, ins := range inserts {
		if _, err := db.Exec(ins); err != nil {
			t.Fatalf("exec insert %q: %v", ins, err)
		}
	}
	return path
}

func TestReadApiKeyFromAuthDB_HitActiveRow(t *testing.T) {
	const (
		want     = "0123456789abcdef0123456789abcdef"
		inactive = "ffffffffffffffffffffffffffffffff"
		other    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	path := makeAuthDB(t,
		`CREATE TABLE Tokens_2 (Id INTEGER PRIMARY KEY AUTOINCREMENT, Value TEXT, AppName TEXT, IsActive INTEGER)`,
		`INSERT INTO Tokens_2 (Id, Value, AppName, IsActive) VALUES (1, '`+inactive+`', 'PandaNexus', 0)`,
		`INSERT INTO Tokens_2 (Id, Value, AppName, IsActive) VALUES (2, '`+want+`', 'PandaNexus', 1)`,
		`INSERT INTO Tokens_2 (Id, Value, AppName, IsActive) VALUES (3, '`+other+`', 'SenPlayer', 1)`,
	)
	got, err := ReadApiKeyFromAuthDB(path)
	if err != nil {
		t.Fatalf("ReadApiKeyFromAuthDB: %v", err)
	}
	if got != want {
		t.Errorf("取回的 key 不符: got %q want %q", got, want)
	}
}

func TestReadApiKeyFromAuthDB_VariantValueColumns(t *testing.T) {
	const want = "00112233445566778899aabbccddeeff"
	for _, col := range []string{"Token", "AccessToken", "value"} {
		t.Run(col, func(t *testing.T) {
			// 列名大小写也容忍（value）。
			path := makeAuthDB(t,
				`CREATE TABLE Tokens_2 (Id INTEGER PRIMARY KEY, `+col+` TEXT, AppName TEXT, IsActive INTEGER)`,
				`INSERT INTO Tokens_2 (Id, `+col+`, AppName, IsActive) VALUES (5, '  `+want+`  ', 'PandaNexus', 1)`,
			)
			got, err := ReadApiKeyFromAuthDB(path)
			if err != nil {
				t.Fatalf("ReadApiKeyFromAuthDB(%s): %v", col, err)
			}
			if got != want {
				t.Errorf("trim 后的 key 不符: got %q want %q", got, want)
			}
		})
	}
}

func TestReadApiKeyFromAuthDB_MultiRowPicksLatestID(t *testing.T) {
	const (
		older = "11111111111111111111111111111111"
		newer = "22222222222222222222222222222222"
	)
	path := makeAuthDB(t,
		`CREATE TABLE Tokens_2 (Id INTEGER PRIMARY KEY, AccessToken TEXT, AppName TEXT, IsActive INTEGER)`,
		`INSERT INTO Tokens_2 (Id, AccessToken, AppName, IsActive) VALUES (9, '`+newer+`', 'PandaNexus', 1)`,
		`INSERT INTO Tokens_2 (Id, AccessToken, AppName, IsActive) VALUES (4, '`+older+`', 'PandaNexus', 1)`,
	)
	got, err := ReadApiKeyFromAuthDB(path)
	if err != nil {
		t.Fatalf("ReadApiKeyFromAuthDB: %v", err)
	}
	if got != newer {
		t.Errorf("多行应取 Id 最新一条: got %q want %q", got, newer)
	}
}

func TestReadApiKeyFromAuthDB_NoMatch(t *testing.T) {
	const inactive = "cccccccccccccccccccccccccccccccc"
	path := makeAuthDB(t,
		`CREATE TABLE Tokens_2 (Id INTEGER PRIMARY KEY, Value TEXT, AppName TEXT, IsActive INTEGER)`,
		`INSERT INTO Tokens_2 (Id, Value, AppName, IsActive) VALUES (1, '`+inactive+`', 'PandaNexus', 0)`,
		`INSERT INTO Tokens_2 (Id, Value, AppName, IsActive) VALUES (2, '`+inactive+`', 'OtherApp', 1)`,
	)
	got, err := ReadApiKeyFromAuthDB(path)
	if err == nil {
		t.Fatalf("无匹配行应报错，实际返回 %q", got)
	}
	if strings.Contains(err.Error(), inactive) {
		t.Errorf("错误信息不应包含 key: %v", err)
	}
	if !strings.Contains(err.Error(), "PandaNexus") {
		t.Errorf("错误应说明匹配条件: %v", err)
	}
}

func TestReadApiKeyFromAuthDB_FileMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-such", "authentication.db")
	got, err := ReadApiKeyFromAuthDB(path)
	if err == nil {
		t.Fatalf("库文件不存在应报错，实际返回 %q", got)
	}
	if !strings.Contains(err.Error(), "不存在") {
		t.Errorf("错误应说明文件不存在: %v", err)
	}
	if _, err2 := ReadApiKeyFromAuthDB(path); err2 == nil {
		t.Errorf("重复读取仍应报错")
	}
}

func TestReadApiKeyFromAuthDB_TableMissing(t *testing.T) {
	path := makeAuthDB(t, `CREATE TABLE OtherTokens (Id INTEGER PRIMARY KEY, Value TEXT)`)
	got, err := ReadApiKeyFromAuthDB(path)
	if err == nil {
		t.Fatalf("Tokens_2 表不存在应报错，实际返回 %q", got)
	}
	if !strings.Contains(err.Error(), "Tokens_2") {
		t.Errorf("错误应说明 Tokens_2 表不存在: %v", err)
	}
}

func TestReadApiKeyFromAuthDB_EmptyPathAndTooManyWithoutID(t *testing.T) {
	if _, err := ReadApiKeyFromAuthDB("  "); err == nil {
		t.Errorf("空路径应报错")
	}
	path := makeAuthDB(t,
		`CREATE TABLE Tokens_2 (Value TEXT, AppName TEXT, IsActive INTEGER)`,
		`INSERT INTO Tokens_2 (Value, AppName, IsActive) VALUES ('dddddddddddddddddddddddddddddddd', 'PandaNexus', 1)`,
		`INSERT INTO Tokens_2 (Value, AppName, IsActive) VALUES ('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', 'PandaNexus', 1)`,
	)
	_, err := ReadApiKeyFromAuthDB(path)
	if err == nil {
		t.Fatal("无 Id 列且多行匹配应报错")
	}
	if strings.Contains(err.Error(), "dddddddd") || strings.Contains(err.Error(), "eeeeeeee") {
		t.Errorf("错误信息不应包含 key: %v", err)
	}
}
