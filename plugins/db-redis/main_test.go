package main

import (
	"context"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// newTestImpl 构造测试用 impl。
func newTestImpl(t *testing.T) *impl {
	t.Helper()
	return &impl{conn: map[string]*engine{}}
}

// TestConnectROWriteRejected 连接级只读双保险：
// WriteAllowed=false → 插件层拒绝写命令（ADR-005；即使宿主守卫被绕过）。
func TestConnectROWriteRejected(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	if err := i.Connect(ctx, "ro", types.ConnConfig{WriteAllowed: false}); err != nil {
		t.Fatalf("Connect(ro): %v", err)
	}
	// 读命令放行
	q, err := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "ro"},
		SQL:             "SET k v", // 守卫会在宿主拦，但插件只读连接也应拒绝
	})
	// query 能力本身不校验写（守卫在宿主）；这里验证 write 通道的连接级只读
	_ = q
	if err != nil {
		// SET 在 query 通道上出错（miniredis 不区分）→ 若失败也符合只读语义，但不断言
		t.Logf("query SET on ro (expected possibly rejected): %v", err)
	}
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

// TestRESPRoundTrip 真实 RESP 协议往返：SET → GET → KEYS → TYPE → DBSIZE。
func TestRESPRoundTrip(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	if err := i.Connect(ctx, "demo", types.ConnConfig{WriteAllowed: true}); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// SET（写通道）
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET foo bar",
	}); err != nil {
		t.Fatalf("write SET: %v", err)
	}
	// GET（读通道）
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
	// 重复 SET → 幂等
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
	// KEYS（读通道）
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
	// TYPE + DBSIZE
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

// TestWildcardInstance 通配实例注册：任意 instanceID 未连接 → UNKNOWN_INSTANCE；
// connect 后命中（ADR-012）。
func TestWildcardInstance(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	_, err := i.connFor("demo")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(demo) before connect should be UNKNOWN_INSTANCE, got %v", err)
	}
	if err := i.Connect(ctx, "demo", types.ConnConfig{WriteAllowed: true}); err != nil {
		t.Fatalf("Connect(demo): %v", err)
	}
	e, err := i.connFor("demo")
	if err != nil {
		t.Fatalf("connFor after connect: %v", err)
	}
	if e.srv == nil {
		t.Fatal("engine srv nil")
	}
	_ = i.Close(ctx, "demo")
}

// TestSchemaKeys schema 返回键列表（05 §1.3 db.schema 语义）。
func TestSchemaKeys(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	if err := i.Connect(ctx, "demo", types.ConnConfig{WriteAllowed: true}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET a 1",
	}); err != nil {
		t.Fatalf("SET a: %v", err)
	}
	if _, err := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "SET b 2",
	}); err != nil {
		t.Fatalf("SET b: %v", err)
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
	// 直接经 connFor 断言（Query 的前置空命令检查不影响连接查找语义）
	_, err := i.connFor("ghost")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
	// Query 走过连接查找路径也应有相同语义
	_, err = i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "ghost"},
		SQL:             "GET k",
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("Query(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
}
