package main

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/waylondev/loom/sdk/types"
)

// TestBuildConnConfigSimpleProtocol 断言连接使用 simple protocol：
// 只有它能让整串 SQL（多语句、PL/pgSQL 块）原样交给 PG，与 psql 一致。
// 同时断言**没有**任何只读开关——权限归 PG 账号。
func TestBuildConnConfigSimpleProtocol(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN: "postgres://u:p@127.0.0.1:5432/db?sslmode=disable",
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Fatalf("exec mode=%v (want simple protocol)", pc.DefaultQueryExecMode)
	}
	if got := pc.RuntimeParams["default_transaction_read_only"]; got != "" {
		t.Fatalf("plugin must not inject read-only param, got %q", got)
	}
	// DSN 的其它参数不被破坏
	if pc.User != "u" || pc.Database != "db" {
		t.Errorf("dsn parse broken: user=%q db=%q", pc.User, pc.Database)
	}
}

// TestBuildConnConfigParams Params → pgx 运行期参数（ADR-018）。
func TestBuildConnConfigParams(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN: "postgres://u@h/db?sslmode=disable",
		Params: map[string]string{
			"application_name": "loom-agent",
			"connect_timeout":  "7",
		},
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc.RuntimeParams["application_name"] != "loom-agent" {
		t.Errorf("application_name=%q", pc.RuntimeParams["application_name"])
	}
	if pc.ConnectTimeout.Seconds() != 7 {
		t.Errorf("connect_timeout=%v", pc.ConnectTimeout)
	}
}

// TestBuildConnConfigBadDSN DSN 缺失/非法 → BAD_ARGUMENT（exit 2），不是崩溃。
func TestBuildConnConfigBadDSN(t *testing.T) {
	if _, err := buildConnConfig(types.ConnConfig{}); err == nil {
		t.Error("empty dsn must fail")
	}
	_, err := buildConnConfig(types.ConnConfig{DSN: "://bad"})
	if err == nil {
		t.Fatal("invalid dsn must fail")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("code=%v (want BAD_ARGUMENT)", err)
	}
}

// TestUnknownInstance 未 Connect 就调用 → UNKNOWN_INSTANCE（ADR-010 路由）。
func TestUnknownInstance(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Invoke(context.Background(), "missing", "db.query", map[string]any{"sql": "SELECT 1"})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("code=%v (want UNKNOWN_INSTANCE)", err)
	}
}

// TestInvokeUnknownCapability 能力未实现 → SERVICE_NOT_AVAILABLE。
func TestInvokeUnknownCapability(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Invoke(context.Background(), "x", "db.nosuch", map[string]any{})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrServiceNotAvailable {
		t.Fatalf("code=%v (want SERVICE_NOT_AVAILABLE)", err)
	}
}

// TestManifestContract manifest 自述必须满足宿主 registry.Validate 的 fail-closed 要求。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "db" || m.Driver != "postgres" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	for _, c := range m.Capabilities {
		if !strings.HasPrefix(c, "db.") {
			t.Errorf("capability %q must be prefixed with db.", c)
		}
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("capability %q must declare config_schemas (ADR-016)", c)
		}
		if _, ok := m.OutputSchemas[c]; !ok {
			t.Errorf("capability %q must declare output_schemas (ADR-041)", c)
		}
	}
}

// TestNormJSONSafe 结果值必须可 JSON 序列化（信封约束）：
// 二进制出成 {"$b64":"..."}（ADR-084）、时间 RFC3339。
func TestNormJSONSafe(t *testing.T) {
	if b, ok := types.DecodeBinaryValue(norm([]byte("abc"))); !ok || string(b) != "abc" {
		t.Errorf("bytea → {\"$b64\":...}, got %#v", norm([]byte("abc")))
	}
	if got := norm(nil); got != nil {
		t.Errorf("nil → nil, got %v", got)
	}
	if got := norm(int64(7)); got != int64(7) {
		t.Errorf("int64 passthrough, got %v", got)
	}
}

// TestNormComposite 非标量类型必须还原成 JSON 原生形状。
// 回归：曾分别输出 "[17 17 ...]"（uuid）、"{10800000000 2 0 true}"（interval）、
// "map[b:中文 k:1]"（jsonb）、"[1 2 3]"（数组）——都是 fmt 结构，agent 无法消费。
func TestNormComposite(t *testing.T) {
	u := [16]byte{0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33, 0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55}
	if got := norm(u); got != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("uuid → text, got %v", got)
	}
	iv := pgtype.Interval{Microseconds: 10800000000, Days: 2, Valid: true}
	got := norm(iv)
	if s, ok := got.(string); !ok || !strings.Contains(s, "day") || strings.HasPrefix(s, "{") {
		t.Errorf("interval → PG text, got %v (%T)", got, got)
	}
	arr, ok := norm([]any{int64(1), "x"}).([]any)
	if !ok || len(arr) != 2 || arr[0] != int64(1) {
		t.Errorf("array → JSON array, got %v (%T)", arr, arr)
	}
	obj, ok := norm(map[string]any{"k": int64(1)}).(map[string]any)
	if !ok || obj["k"] != int64(1) {
		t.Errorf("jsonb → JSON object, got %v (%T)", obj, obj)
	}
}

// TestNormNumeric 断言 NUMERIC 归一化为十进制文本，而非泄漏 pgtype.Numeric
// 的内部 big.Int/Exp 结构（回归：曾输出 "{13500000 -2 false finite true}"）。
func TestNormNumeric(t *testing.T) {
	// 120000.50 = 12000050 * 10^-2
	n := pgtype.Numeric{Int: big.NewInt(12000050), Exp: -2, Valid: true}
	got := norm(n)
	if got != "120000.50" {
		t.Fatalf("Numeric → 十进制文本，got %v", got)
	}
}

// TestTrimTablesCap 断言 db.schema 信封上限（ADR-102）：
// 超限按表截断、首表无论多大必留、总数如实、未超限不标截断。
func TestTrimTablesCap(t *testing.T) {
	big := strings.Repeat("x", schemaCapBytes/4)
	mk := func(names ...string) []any {
		out := make([]any, 0, len(names))
		for _, n := range names {
			out = append(out, map[string]any{
				"name":    n,
				"columns": []any{map[string]any{"name": "c", "type": big}},
			})
		}
		return out
	}

	// 4 张约 256 KiB 的表：只装得下 3 张，第 4 张必须被省略。
	kept, total, cut := trimTables(mk("t1", "t2", "t3", "t4"))
	if !cut || total != 4 || len(kept) != 3 {
		t.Fatalf("want kept=3 total=4 cut=true, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 未超限：不标截断。
	kept, total, cut = trimTables(mk("a"))
	if len(kept) != 1 || total != 1 || cut {
		t.Fatalf("no cut expected, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 空 schema：不崩、不标截断。
	kept, total, cut = trimTables(nil)
	if len(kept) != 0 || total != 0 || cut {
		t.Fatalf("empty schema, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}
}

// TestSchemaDeclaresTruncated db.schema 出参必须声明 truncated 并列入 required。
func TestSchemaDeclaresTruncated(t *testing.T) {
	out := string(manifestJSON().OutputSchemas["db.schema"])
	if !strings.Contains(out, `"truncated"`) || !strings.Contains(out, `["tables", "truncated"]`) {
		t.Fatalf("db.schema output schema must declare truncated, got %s", out)
	}
}

// TestSummarizeCompleted 锁住 ADR-107 的判定：只统计非事务控制语句，
// 只有服务端回过 COMMIT 才算落库（PG 多语句共享一个隐式事务，出错整批回滚）。
func TestSummarizeCompleted(t *testing.T) {
	cases := []struct {
		name       string
		tags       []string
		statements int
		rows       int64
		committed  bool
	}{
		{"隐式多语句半批（无 COMMIT）", []string{"INSERT 0 1"}, 1, 1, false},
		{"显式事务半批（BEGIN 后失败）", []string{"BEGIN", "INSERT 0 1"}, 1, 1, false},
		{"COMMIT 已执行后失败", []string{"BEGIN", "INSERT 0 1", "COMMIT"}, 1, 1, true},
		{"累计多条", []string{"INSERT 0 2", "UPDATE 3"}, 2, 5, false},
		{"只有事务控制语句", []string{"BEGIN", "ROLLBACK"}, 0, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var rs []*pgconn.Result
			for _, tag := range c.tags {
				rs = append(rs, &pgconn.Result{CommandTag: pgconn.NewCommandTag(tag)})
			}
			st, rows, committed := summarizeCompleted(rs)
			if st != c.statements || rows != c.rows || committed != c.committed {
				t.Fatalf("got statements=%d rows=%d committed=%v; want %d %d %v",
					st, rows, committed, c.statements, c.rows, c.committed)
			}
		})
	}
}

// 分离式凭据（ADR-141 的 login 场景）：口令从密钥存处来，DSN 里不带口令。
func TestBuildConnConfigSplitCredentials(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN:    "postgres://db.internal:5432/app?sslmode=disable",
		Params: map[string]string{"password": "s3cr3t", "user": "alice"},
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc.Password != "s3cr3t" {
		t.Errorf("password 没从 params 补进来: %q", pc.Password)
	}
	if pc.User != "alice" {
		t.Errorf("user 没从 params 补进来: %q", pc.User)
	}
	if pc.Host != "db.internal" || pc.Database != "app" {
		t.Errorf("DSN 其余部分被破坏: host=%q db=%q", pc.Host, pc.Database)
	}
	// DSN 自己带了口令 → 以 DSN 为准（显式写的赢，不覆盖）
	pc2, err := buildConnConfig(types.ConnConfig{
		DSN:    "postgres://u:fromdsn@h/db",
		Params: map[string]string{"password": "fromstore", "user": "other"},
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc2.Password != "fromdsn" || pc2.User != "u" {
		t.Errorf("DSN 里的凭据必须优先: user=%q pass=%q", pc2.User, pc2.Password)
	}
}
