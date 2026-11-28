package guard

import (
	"context"
	"strings"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// FuzzCheckDBSQL 稳定性 + 契约 fuzz（07 §3 / 05 §5 fuzz 冒烟）：
//   - 任意输入不得 panic（分类器/拆分器/剥离器对畸形输入健壮）；
//   - 返回的拒绝错误必须是 READONLY_VIOLATION（语句分类拒绝，非 POLICY_INVALID——
//     POLICY_INVALID 只留给 H2 结构性问题）；
//   - 通过（err==nil）的输入分类必须 ∈ {read, write}，绝不出现 ClassReject 却无拒绝。
func FuzzCheckDBSQL(f *testing.F) {
	// 种子语料：正例 + 各类反例（与 guard_test 对齐）
	seeds := []string{
		"SELECT * FROM users",
		"SELECT 1",
		"SELECT 'delete from users'",
		"DELETE FROM users WHERE id=1",
		"UPDATE users SET name='x'",
		"INSERT INTO users (name) VALUES ('x')",
		"MERGE INTO t USING s ON t.id=s.id WHEN MATCHED THEN UPDATE SET name=s.name",
		"CREATE TABLE t (id INT)",
		"DROP TABLE users",
		"BEGIN",
		"DO $$ BEGIN NULL; END $$",
		"ANALYZE users",
		"VACUUM",
		"SELECT * INTO newt FROM users",
		"SELECT * FROM users FOR UPDATE",
		"SELECT * FROM users FOR NO KEY UPDATE",
		"EXPLAIN ANALYZE UPDATE users SET name='x'",
		"WITH del AS (DELETE FROM users RETURNING id) SELECT * FROM del",
		"FOOBAR SELECT 1",
		"SELECT 1; DELETE FROM users",
		"",
		";;;",
		"'",
		"\"",
		"$$",
		"/*",
		"--",
		"SELECT 1 -- comment with DELETE",
		"/*! DELETE */ SELECT 1",
		"SELECT * FROM users FOR SHARE",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		res, err := Check(context.Background(), "db.query", map[string]any{"sql": sql}, "sql", DialectGeneric)
		if err != nil {
			// 拒绝只允许两类语义错误码（fail-closed，05 §1.1/H9）：
			//   READONLY_VIOLATION —— 语句分类拒绝；
			//   POLICY_INVALID    —— H2 结构性问题（sqlParam 缺失 / SQL 为空）。
			if pe, ok := err.(*types.PluginError); !ok ||
				(pe.Code != types.ErrReadOnlyViolation && pe.Code != types.ErrPolicyInvalid) {
				t.Fatalf("db.query %q: unexpected error code %v", sql, err)
			}
			return
		}
		// 通过 → 分类不得是 ClassReject（自相矛盾）
		if res.Class == ClassReject {
			t.Fatalf("db.query %q: nil error but ClassReject", sql)
		}
		_ = res.Class
	})
}

// FuzzSplitSQL splitter 稳定性（任意输入不 panic；拆出的语句非空）。
func FuzzSplitSQL(f *testing.F) {
	for _, s := range []string{"", "SELECT 1", "SELECT 1; DELETE FROM t", ";;;", "a'b;c", "-- ;"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		stmts := SplitSQL(sql)
		for _, st := range stmts {
			if strings.TrimSpace(st) == "" {
				t.Fatalf("SplitSQL produced empty statement from %q", sql)
			}
		}
	})
}
