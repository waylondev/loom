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
		res, err := Check(context.Background(), "db.query", map[string]any{"sql": sql}, "sql", DialectGeneric)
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
		if _, err := Check(context.Background(), "db.query", map[string]any{"sql": sql}, "sql", DialectGeneric); err == nil {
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
		res, err := Check(context.Background(), "db.write", map[string]any{"sql": sql}, "sql", DialectGeneric)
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
		if _, err := Check(context.Background(), "db.write", map[string]any{"sql": sql}, "sql", DialectGeneric); err == nil {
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
	_, err := Check(context.Background(), "db.query", map[string]any{"sql": "DELETE FROM t"}, "sql", DialectGeneric)
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("statement reject must be READONLY_VIOLATION, got %v", err)
	}
	// H2：sqlParam 缺失 → POLICY_INVALID
	_, err = Check(context.Background(), "db.query", map[string]any{"sql": "SELECT 1"}, "", DialectGeneric)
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
		`SELECT * FROM users`,                   // 读混入写
		`SELECT 1; INSERT INTO users VALUES(1)`, // 混合批次
		`CREATE TABLE t (id INT)`,               // DDL
		`DROP TABLE users`,                      // DDL
		`WITH a AS (SELECT 1) SELECT * FROM a`,  // 纯读 CTE 在写路径
		`SELECT * FROM users FOR UPDATE`,        // 锁
		`EXPLAIN ANALYZE SELECT 1`,              // 真实执行
		`;;;`,                                   // 空
	)
}

func TestOmittedQuotedReject(t *testing.T) {
	// 引号内 DELETE 不触发拒绝；真 DELETE 触发
	readPass(t, `SELECT 'DELETE FROM x'`)
	readReject(t, `DELETE FROM x`)
}

// TestEmptySQL SQL 为空 → POLICY_INVALID（H2 fail-closed）
func TestEmptySQL(t *testing.T) {
	_, err := Check(context.Background(), "db.write", map[string]any{"sql": ""}, "sql", DialectGeneric)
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

// ---- ADR-013：guard.dialect=redis 分派（05 §1.3 白名单接线） ----

// redisCheck 按 Redis 方言执 db.query / db.write 断言。
func redisCheck(t *testing.T, wantWrite bool, cmd string) (*Result, error) {
	t.Helper()
	svc := "db.query"
	if wantWrite {
		svc = "db.write"
	}
	return Check(context.Background(), svc, map[string]any{"sql": cmd}, "sql", DialectRedis)
}

func TestRedisDialectRead(t *testing.T) {
	// dialiect=redis 时 SELECT 不再被当 SQL 分类（未知动词），而是走 Redis 命令白名单
	for _, cmd := range []string{
		"GET k", "MGET a b", "KEYS *", "HGETALL h", "LRANGE l 0 -1",
		"ZRANGE z 0 -1", "XREAD COUNT 5 STREAMS s 0", "PING", "TYPE k", "EXISTS k",
	} {
		res, err := redisCheck(t, false, cmd)
		if err != nil {
			t.Errorf("db.query(redis) should pass %q: %v", cmd, err)
			continue
		}
		if res.Class != ClassRead {
			t.Errorf("db.query(redis) %q: expected read, got %s", cmd, res.Class)
		}
	}
}

// TestRedisTTLPTTLRead TTL/PTTL 是纯读（ADR-015 修正：从写表移入读表）。
func TestRedisTTLPTTLRead(t *testing.T) {
	for _, cmd := range []string{"TTL k", "PTTL k"} {
		res, err := redisCheck(t, false, cmd)
		if err != nil {
			t.Errorf("db.query(redis) should pass read %q: %v", cmd, err)
			continue
		}
		if res.Class != ClassRead {
			t.Errorf("db.query(redis) %q: expected read, got %s", cmd, res.Class)
		}
		// db.write(redis) 下 TTL/PTTL 是读命令 → 拒绝（不能当写放行）
		if _, err := redisCheck(t, true, cmd); err == nil {
			t.Errorf("db.write(redis) should reject read %q", cmd)
		}
	}
	// SORT 整体按写命令（ADR-015：无 STORE 也拒绝于 db.query；含 STORE 变体同）
	for _, cmd := range []string{"SORT k", "SORT k STORE out"} {
		if _, err := redisCheck(t, false, cmd); err == nil {
			t.Errorf("db.query(redis) should reject write %q", cmd)
		}
		if _, err := redisCheck(t, true, cmd); err != nil {
			t.Errorf("db.write(redis) should pass %q: %v", cmd, err)
		}
	}
}

// TestWriteOpsSingleSource VerifyOps 是写策略词表单一来源（ADR-015）：
// SQL 四动词 + Redis 写命令都在内，且排序稳定（policy 校验可用）。
func TestWriteOpsSingleSource(t *testing.T) {
	ops := WriteOps()
	if len(ops) < len(writeVerbs)+len(redisWrite)-1 { // 去重后仍应覆盖两类写集合
		t.Fatalf("WriteOps too small: %d", len(ops))
	}
	seen := map[string]bool{}
	for i, op := range ops {
		if seen[op] {
			t.Fatalf("duplicate op %q", op)
		}
		seen[op] = true
		if i > 0 && ops[i-1] > op {
			t.Fatalf("WriteOps not sorted at %d: %q > %q", i, ops[i-1], op)
		}
	}
	for v := range writeVerbs {
		if !seen[v] {
			t.Errorf("WriteOps missing SQL write verb %q", v)
		}
	}
	for v := range redisWrite {
		if !seen[v] {
			t.Errorf("WriteOps missing redis write command %q", v)
		}
	}
	// 关键不变量：双向 disjoint（读表与写表不再有交集 → TTL/PTTL 已归读）
	for v := range redisRead {
		if redisWrite[v] {
			t.Errorf("redis command %q in both read and write tables (TTL/PTTL 歧义回归)", v)
		}
	}
	// DDL / 边界动词不在 WriteOps（写策略永远放行不了 DDL，H9）
	for _, v := range []string{"CREATE", "DROP", "ALTER", "TRUNCATE", "SET"} {
		if v == "SET" {
			continue // redis 写命令 SET 应存在；SQL 动词 SET 不在
		}
		if seen[v] {
			t.Errorf("boundary verb %q must not be in WriteOps", v)
		}
	}
}

func TestRedisDialectReadReject(t *testing.T) {
	// 写命令在 db.query 下拒绝（READONLY_VIOLATION）
	for _, cmd := range []string{
		"SET k v", "INCR c", "DEL k", "LPUSH l a", "HSET h f v", "SORT k STORE out",
	} {
		if _, err := redisCheck(t, false, cmd); err == nil {
			t.Errorf("db.query(redis) should reject write command %q", cmd)
			continue
		}
	}
	// 拒绝表：执行/管理命令在任何上下文拒绝（05 §1.3）
	for _, cmd := range []string{
		"EVAL 'return 1' 0", "EVALSHA abc 0", "FCALL f 0", "FLUSHALL",
		"CONFIG GET *", "SHUTDOWN NOSAVE", "DEBUG SLEEP 1", "ACL WHOAMI",
	} {
		if _, err := redisCheck(t, false, cmd); err == nil {
			t.Errorf("db.query(redis) should reject denied command %q", cmd)
		}
	}
	// 未知命令 fail-closed
	if _, err := redisCheck(t, false, "FOOBAR k"); err == nil {
		t.Error("db.query(redis) should reject unknown command")
	}
	// 空命令 → POLICY_INVALID（H2 fail-closed）
	_, err := redisCheck(t, false, "   \n ")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPolicyInvalid {
		t.Fatalf("empty redis command must be POLICY_INVALID, got %v", err)
	}
}

func TestRedisDialectWrite(t *testing.T) {
	// db.write(redis) 只放行写命令
	for _, cmd := range []string{
		"SET k v", "INCR c", "DEL k", "MSET a 1 b 2", "EXPIRE k 100", "RENAME a b",
	} {
		res, err := redisCheck(t, true, cmd)
		if err != nil {
			t.Errorf("db.write(redis) should pass %q: %v", cmd, err)
			continue
		}
		if res.Class != ClassWrite {
			t.Errorf("db.write(redis) %q: expected write, got %s", cmd, res.Class)
		}
	}
	// 读命令混入写 → 拒绝
	for _, cmd := range []string{
		"GET k", "KEYS *", "PING", "TYPE k",
	} {
		if _, err := redisCheck(t, true, cmd); err == nil {
			t.Errorf("db.write(redis) should reject read command %q", cmd)
		}
	}
}

func TestRedisDialectMultiLine(t *testing.T) {
	// 批模式：多命令按行分类；任一拒绝 → 整体拒绝（H3 多语句防绕过）
	if _, err := redisCheck(t, false, "GET a\nGET b"); err != nil {
		t.Errorf("multi read lines should pass: %v", err)
	}
	if _, err := redisCheck(t, false, "GET a\nSET b 1"); err == nil {
		t.Error("multi lines with write should reject in db.query")
	}
	// 首行非读（写命令）在 db.query 下拒绝
	if _, err := redisCheck(t, false, "SET a 1\nGET a"); err == nil {
		t.Error("leading write line should reject in db.query")
	}
}

// TestDialectNotRedis 非 redis 方言（generic 缺省）不把命令当 Redis 处理 —— fail-closed 仍成立。
func TestDialectNotRedis(t *testing.T) {
	// generic 下 GET 是未知 SQL 动词 → 拒绝（FOOBAR 同路径）
	for _, sql := range []string{"GET k", "SET k v", "DEL k"} {
		if _, err := Check(context.Background(), "db.query",
			map[string]any{"sql": sql}, "sql", DialectGeneric); err == nil {
			t.Errorf("generic db.query should reject non-SQL %q", sql)
		}
	}
	// 缺省 dialect（""）在 checkDBSQL 内被归一为 generic
	if _, err := Check(context.Background(), "db.query",
		map[string]any{"sql": "GET k"}, "sql", Dialect("")); err == nil {
		t.Error("empty dialect should default to generic and reject non-SQL")
	}
}

// ---- ADR-013：postgres/mysql/oracle 方言放行/拒绝用例 ----
//
// MVP（05 §1.2）：postgres/mysql/oracle 分类器先与 generic 一致（细分走后续 ADR），
// 但**分派链路**必须成立——dialect != redis 一律走 SQL 分类器，且：
//   - 标准读写放行（SELECT/INSERT…）行为与 generic 一致；
//   - 方言专属语法的危险面仍被 fail-closed 拦截（SELECT INTO、FOR UPDATE、EXPLAIN ANALYZE、
//     DDL、未知动词）。
func TestDialectSQLFamily(t *testing.T) {
	for _, d := range []Dialect{DialectGeneric, DialectPostgres, DialectMySQL, DialectOracle} {
		// 读放行
		for _, sql := range []string{
			"SELECT * FROM users WHERE id=1",
			"SELECT name FROM t ORDER BY id LIMIT 10",
			"VALUES (1, 2)",
			"WITH x AS (SELECT 1) SELECT * FROM x",
		} {
			if _, err := Check(context.Background(), "db.query",
				map[string]any{"sql": sql}, "sql", d); err != nil {
				t.Errorf("%s db.query should pass %q: %v", d, sql, err)
			}
		}
		// 写放行（db.write）
		for _, sql := range []string{
			"INSERT INTO t (a) VALUES (1)",
			"UPDATE t SET a=1 WHERE id=1",
			"DELETE FROM t WHERE id=1",
			"MERGE INTO t USING s ON (t.id=s.id) WHEN MATCHED THEN UPDATE SET t.a=s.a",
		} {
			if _, err := Check(context.Background(), "db.write",
				map[string]any{"sql": sql}, "sql", d); err != nil {
				t.Errorf("%s db.write should pass classify %q: %v", d, sql, err)
			}
		}
		// 危险面 fail-closed（所有 SQL 方言一致拒绝）
		for _, sql := range []string{
			"SELECT * INTO new_t FROM old_t", // SELECT INTO
			"SELECT * FROM t FOR UPDATE",     // FOR 锁
			"SELECT * FROM t FOR SHARE",
			"EXPLAIN ANALYZE SELECT * FROM t", // 真实执行
			"CREATE TABLE t (id int)",         // DDL（写接口外）
			"DROP TABLE t",
			"TRUNCATE t",
			"DO $$ BEGIN NULL; END $$", // 过程块
			"GET k",                    // 未知动词（命令误作 SQL）
		} {
			if _, err := Check(context.Background(), "db.query",
				map[string]any{"sql": sql}, "sql", d); err == nil {
				t.Errorf("%s db.query should reject %q", d, sql)
			}
		}
	}
}

// TestDialectSQLFamilyRedisIsolation redis 方言不进 SQL 路径（命令不误当 SQL 动词）。
func TestDialectSQLFamilyRedisIsolation(t *testing.T) {
	// generic/postgres/mysql/oracle：命令文本是 SQL 上下文 → 未知动词拒绝
	for _, d := range []Dialect{DialectGeneric, DialectPostgres, DialectMySQL, DialectOracle} {
		for _, cmd := range []string{"GET k", "SET k v", "DEL k"} {
			if _, err := Check(context.Background(), "db.query",
				map[string]any{"sql": cmd}, "sql", d); err == nil {
				t.Errorf("%s db.query should reject non-SQL %q", d, cmd)
			}
		}
	}
	// redis：同样文本走命令分类器 → GET 放行（读）、SET 拒绝（写命令在 db.query）
	if _, err := Check(context.Background(), "db.query",
		map[string]any{"sql": "GET k"}, "sql", DialectRedis); err != nil {
		t.Errorf("redis db.query should pass GET %v", err)
	}
	if _, err := Check(context.Background(), "db.query",
		map[string]any{"sql": "SET k v"}, "sql", DialectRedis); err == nil {
		t.Error("redis db.query should reject SET")
	}
}
