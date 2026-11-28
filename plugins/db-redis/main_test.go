package main

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/loom-cli/loom-sdk/types"
)

// newTestImpl 构造测试用 impl。
func newTestImpl(t *testing.T) *impl {
	t.Helper()
	return &impl{conn: map[string]*engine{}}
}

// testDSN 起一个真实 Redis 协议服务端（miniredis 仅作**测试服务端**，ADR-024：
// 生产路径一律走官方 go-redis 客户端，插件不内置任何替代后端）。
func testDSN(t *testing.T) string {
	t.Helper()
	srv := miniredis.RunT(t)
	return "redis://" + srv.Addr() + "/0"
}

// connect 建立真实连接（DSN 指向测试服务端）。
func connect(t *testing.T, i *impl, instance string, writeAllowed bool) {
	t.Helper()
	if err := i.Connect(context.Background(), instance, types.ConnConfig{
		DSN:          testDSN(t),
		WriteAllowed: writeAllowed,
	}); err != nil {
		t.Fatalf("Connect(%s): %v", instance, err)
	}
}

// TestConnectRequiresDSN DSN 缺失 → BAD_ARGUMENT（fail-closed，不静默起替代后端）。
func TestConnectRequiresDSN(t *testing.T) {
	i := newTestImpl(t)
	err := i.Connect(context.Background(), "demo", types.ConnConfig{WriteAllowed: true})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("empty dsn must be BAD_ARGUMENT, got %v", err)
	}
}

// TestConnectUnreachable 不可达地址 → CONNECT_FAILED（真实拨号，不降级）。
func TestConnectUnreachable(t *testing.T) {
	i := newTestImpl(t)
	err := i.Connect(context.Background(), "demo", types.ConnConfig{
		DSN: "redis://127.0.0.1:1/0", WriteAllowed: true,
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrConnectFailed {
		t.Fatalf("unreachable dsn must be CONNECT_FAILED, got %v", err)
	}
}

// TestConnectROWriteRejected 连接级只读双保险：
// WriteAllowed=false → 插件层拒绝写命令（ADR-005；即使宿主守卫被绕过）。
func TestConnectROWriteRejected(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "ro", false)

	w, werr := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "ro"},
		SQL:             "SET k v",
	})
	if werr == nil {
		t.Fatalf("write on read-only connection must fail, got %+v", w)
	}
	if pe, ok := werr.(*types.PluginError); !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("expected READONLY_VIOLATION, got %v", werr)
	}
	_ = i.Close(ctx, "ro")
}

// TestRoundTrip 真实协议往返：SET → GET → KEYS → TYPE → DBSIZE（走官方 go-redis）。
func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo", true)

	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET foo bar",
	}); err != nil {
		t.Fatalf("write SET: %v", err)
	}
	res, err := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "GET foo",
	})
	if err != nil {
		t.Fatalf("query GET: %v", err)
	}
	if res.RowCount != 1 || len(res.Rows) != 1 {
		t.Fatalf("GET result shape: %+v", res)
	}
	if v, _ := res.Rows[0][0].(string); v != "bar" {
		t.Fatalf("GET foo = %v, want bar", res.Rows[0][0])
	}
	// 重复 SET → 覆盖
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET foo baz",
	}); err != nil {
		t.Fatalf("write SET#2: %v", err)
	}
	res2, _ := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "GET foo",
	})
	if v, _ := res2.Rows[0][0].(string); v != "baz" {
		t.Fatalf("GET foo after re-SET = %v, want baz", res2.Rows[0][0])
	}
	// KEYS / TYPE / DBSIZE
	kres, err := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "KEYS *",
	})
	if err != nil {
		t.Fatalf("query KEYS: %v", err)
	}
	if kres.RowCount != 1 || len(kres.Rows) != 1 {
		t.Fatalf("KEYS result: %+v", kres)
	}
	if v, _ := kres.Rows[0][0].(string); v != "foo" {
		t.Fatalf("KEYS * should yield foo, got %v", kres.Rows[0][0])
	}
	ty, _ := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "TYPE foo",
	})
	if v, _ := ty.Rows[0][0].(string); v != "string" {
		t.Fatalf("TYPE foo = %v, want string", ty.Rows[0][0])
	}
	db, _ := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "DBSIZE",
	})
	if v, _ := db.Rows[0][0].(int64); v != 1 {
		t.Fatalf("DBSIZE = %v, want 1", db.Rows[0][0])
	}
	_ = i.Close(ctx, "demo")
}

// TestGetMissingKeyIsNil 不存在的键 → 一行 nil（不是错误）。
func TestGetMissingKeyIsNil(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo", true)
	res, err := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "GET nope",
	})
	if err != nil {
		t.Fatalf("GET missing key must not error: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != nil {
		t.Fatalf("GET missing key = %+v, want [[nil]]", res.Rows)
	}
}

// TestQuotedValues 命令行引号：含空格的值不被切碎（tokenize）。
func TestQuotedValues(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo", true)
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             `SET greeting "hello world"`,
	}); err != nil {
		t.Fatalf("write quoted SET: %v", err)
	}
	res, err := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "GET greeting",
	})
	if err != nil {
		t.Fatalf("query GET: %v", err)
	}
	if v, _ := res.Rows[0][0].(string); v != "hello world" {
		t.Fatalf("GET greeting = %q, want %q", res.Rows[0][0], "hello world")
	}
	// 未闭合引号 → BAD_ARGUMENT
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             `SET bad "unterminated`,
	}); err == nil {
		t.Fatal("unterminated quote must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("unterminated quote must be BAD_ARGUMENT, got %v", err)
	}
}

// TestWriteStatementsAffected ADR-022：按 Statements 逐条执行，affected = 条数。
func TestWriteStatementsAffected(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo", true)
	w, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET a 1\nSET b 2\nSET c 3",
		Statements:      []string{"SET a 1", "SET b 2", "SET c 3"},
	})
	if err != nil {
		t.Fatalf("write statements: %v", err)
	}
	if w.Affected != 3 {
		t.Fatalf("affected = %d, want 3", w.Affected)
	}
	res, _ := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "DBSIZE",
	})
	if v, _ := res.Rows[0][0].(int64); v != 3 {
		t.Fatalf("DBSIZE = %v, want 3", res.Rows[0][0])
	}
}

// TestWildcardInstance 通配实例注册：未连接 → UNKNOWN_INSTANCE；连接后命中（ADR-012）。
func TestWildcardInstance(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	_, err := i.connFor("demo")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(demo) before connect should be UNKNOWN_INSTANCE, got %v", err)
	}
	connect(t, i, "demo", true)
	e, err := i.connFor("demo")
	if err != nil {
		t.Fatalf("connFor after connect: %v", err)
	}
	if e.cli == nil {
		t.Fatal("engine client nil")
	}
	_ = i.Close(ctx, "demo")
}

// TestSchemaKeys schema 返回键列表（05 §1.3 db.schema 语义）。
func TestSchemaKeys(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo", true)
	for _, cmd := range []string{"SET a 1", "SET b 2"} {
		if _, err := i.Write(ctx, types.WriteRequest{
			InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
			SQL:             cmd,
		}); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	s, err := i.Schema(ctx, types.SchemaRequest{InstanceRequest: types.InstanceRequest{InstanceID: "demo"}})
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if len(s.Tables) != 2 {
		t.Fatalf("schema tables = %d, want 2 (a,b): %+v", len(s.Tables), s.Tables)
	}
	seen := map[string]bool{}
	for _, tb := range s.Tables {
		seen[tb.Name] = true
		if tb.Kind != "key" {
			t.Errorf("table %s kind = %q, want key", tb.Name, tb.Kind)
		}
	}
	if !seen["a"] || !seen["b"] {
		t.Fatalf("schema missing keys: %+v", seen)
	}
	_ = i.Close(ctx, "demo")
}

// TestUnknownInstance 未连接实例 → UNKNOWN_INSTANCE。
func TestUnknownInstance(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	_, err := i.connFor("ghost")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
	_, err = i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "ghost"},
		SQL:             "GET k",
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("Query(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
}

// TestParseRedisDSN DSN 形态：URL / 裸 host:port / 空。
func TestParseRedisDSN(t *testing.T) {
	opt, err := parseRedisDSN("redis://:secret@127.0.0.1:6390/2")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if opt.Addr != "127.0.0.1:6390" || opt.Password != "secret" || opt.DB != 2 {
		t.Fatalf("parsed = %+v", opt)
	}
	opt, err = parseRedisDSN("127.0.0.1:6379")
	if err != nil || opt.Addr != "127.0.0.1:6379" {
		t.Fatalf("bare addr parsed = %+v, err=%v", opt, err)
	}
	if _, err := parseRedisDSN("  "); err == nil {
		t.Fatal("empty dsn must error")
	}
	if _, err := parseRedisDSN("redis://bad url"); err == nil {
		t.Fatal("invalid url must error")
	}
}
