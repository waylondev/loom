package guard

import (
	"context"
	"strings"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// ---- checkDBSQL 语料回归（H3/H9：只读正例 + 各写/边界反例） ----

// readPass 只读语句应通过 db.query（wantWrite=false）。
func readPass(t *testing.T, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		res, err := Check(context.Background(), "db.query", map[string]any{"sql": sql}, "sql")
		if err != nil {
			t.Errorf("db.query should pass %q: %v", sql, err)
			continue
		}
		if res.Class != ClassRead {
			t.Errorf("db.query %q: expected read, got %s", sql, res.Class)
		}
	}
}

// readReject 语句在 db.query 下应拒绝（fail-closed）。
func readReject(t *testing.T, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		if _, err := Check(context.Background(), "db.query", map[string]any{"sql": sql}, "sql"); err == nil {
			t.Errorf("db.query should reject %q", sql)
		} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrReadOnlyViolation {
			t.Errorf("db.query %q: want READONLY_VIOLATION, got %v", sql, err)
		}
	}
}

// writePass 语句在 db.write 下应通过守卫分类（wantWrite=true + 全写）。
func writePass(t *testing.T, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		res, err := Check(context.Background(), "db.write", map[string]any{"sql": sql}, "sql")
		if err != nil {
			t.Errorf("db.write should pass classify %q: %v", sql, err)
			continue
		}
		if res.Class != ClassWrite {
			t.Errorf("db.write %q: expected write, got %s", sql, res.Class)
		}
	}
}

// writeReject 语句在 db.write 下应拒绝（读混入写 / 边界 / 未知）。
func writeReject(t *testing.T, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		if _, err := Check(context.Background(), "db.write", map[string]any{"sql": sql}, "sql"); err == nil {
			t.Errorf("db.write should reject %q", sql)
		}
	}
}

func TestDBReadPass(t *testing.T) {
	readPass(t,
		`SELECT * FROM users`,
		`select id, name from users where id = 1`,
		`SELECT 1`,
		`SHOW TABLES`,
		`DESCRIBE users`,
		`PRAGMA table_info(users)`,
		`VALUES (1, 'a')`,
		`TABLE users`,
		// 字面量里的危险词不误判
		`SELECT 'delete from users' AS x`,
		`SELECT "-- DROP TABLE"`,
		// 注释剥离
		`SELECT 1 -- delete from users`,
		`/* delete */ SELECT 1`,
		// 正常 CTE 读
		`WITH a AS (SELECT 1) SELECT * FROM a`,
	)
}

func TestDBReadReject(t *testing.T) {
	readReject(t,
		`DELETE FROM users WHERE id=1`,
		`UPDATE users SET name='x'`,
		`INSERT INTO users (name) VALUES ('x')`,
		`MERGE INTO t USING s ON t.id=s.id WHEN MATCHED THEN UPDATE SET name=s.name`,
		// H9 边界
		`CREATE TABLE t (id INT)`,
		`ALTER TABLE users ADD COLUMN x INT`,
		`DROP TABLE users`,
		`TRUNCATE TABLE users`,
		`GRANT ALL ON users TO bob`,
		`BEGIN`,
		`COMMIT`,
		`SET ROLE admin`,
		`CALL proc()`,
		`DO $$ BEGIN NULL; END $$`,
		`EXEC sp_foo`,
		`ANALYZE users`,
		`VACUUM`,
		// SELECT INTO / FOR 锁
		`SELECT * INTO newt FROM users`,
		`SELECT * FROM users FOR UPDATE`,
		`SELECT * FROM users FOR SHARE`,
		`SELECT * FROM users FOR NO KEY UPDATE`,
		`SELECT * FROM users FOR KEY SHARE`,
		// EXPLAIN ANALYZE 真实执行
		`EXPLAIN ANALYZE UPDATE users SET name='x'`,
		// WITH 写 CTE
		`WITH del AS (DELETE FROM users RETURNING id) SELECT * FROM del`,
		// 未知动词
		`FOOBAR SELECT 1`,
		`SELECT 1; DELETE FROM users`,
	)
}

// TestDBRejectCode 拒绝错误码必须是 READONLY_VIOLATION（非 POLICY_INVALID）
func TestDBRejectCode(t *testing.T) {
	// 只有 H2 结构性问题才是 POLICY_INVALID；语句分类拒绝是 READONLY_VIOLATION
	_, err := Check(context.Background(), "db.query", map[string]any{"sql": "DELETE FROM t"}, "sql")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("statement reject must be READONLY_VIOLATION, got %v", err)
	}
	// H2：sqlParam 缺失 → POLICY_INVALID
	_, err = Check(context.Background(), "db.query", map[string]any{"sql": "SELECT 1"}, "")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPolicyInvalid {
		t.Fatalf("missing sqlParam must be POLICY_INVALID, got %v", err)
	}
}

func TestDBWritePass(t *testing.T) {
	writePass(t,
		`INSERT INTO users (name) VALUES ('x')`,
		`UPDATE users SET name='x' WHERE id=1`,
		`DELETE FROM users WHERE id=1`,
		`MERGE INTO t USING s ON t.id=s.id WHEN MATCHED THEN DELETE`,
	)
}

func TestDBWriteReject(t *testing.T) {
	writeReject(t,
		`SELECT * FROM users`,                       // 读混入写
		`SELECT 1; INSERT INTO users VALUES(1)`,     // 混合批次
		`CREATE TABLE t (id INT)`,                   // DDL
		`DROP TABLE users`,                          // DDL
		`WITH a AS (SELECT 1) SELECT * FROM a`,      // 纯读 CTE 在写路径
		`SELECT * FROM users FOR UPDATE`,            // 锁
		`EXPLAIN ANALYZE SELECT 1`,                  // 真实执行
		`;;;`,                                       // 空
	)
}

func TestOmittedQuotedReject(t *testing.T) {
	// 引号内 DELETE 不触发拒绝；真 DELETE 触发
	readPass(t, `SELECT 'DELETE FROM x'`)
	readReject(t, `DELETE FROM x`)
}

// TestEmptySQL SQL 为空 → POLICY_INVALID（H2 fail-closed）
func TestEmptySQL(t *testing.T) {
	_, err := Check(context.Background(), "db.write", map[string]any{"sql": ""}, "sql")
	if err == nil {
		t.Fatal("empty sql must fail")
	}
	if !strings.Contains(err.Error(), "fail-closed") && !strings.Contains(err.Error(), "H2") {
		t.Fatalf("empty sql error should mention H2: %v", err)
	}
}

// TestSplitter 拆分器基础行为（多语句）。
func TestSplitter(t *testing.T) {
	stmts := SplitSQL(`SELECT 1; DELETE FROM t`)
	if len(stmts) != 2 {
		t.Fatalf("expected 2 statements, got %d: %v", len(stmts), stmts)
	}
	stmts = SplitSQL(`DELETE FROM t`)
	if len(stmts) != 1 {
		t.Fatalf("expected 1 statement, got %d", len(stmts))
	}
}