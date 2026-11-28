package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// newImpl 构造测试用 impl（临时目录）。
func newImpl(t *testing.T) (*impl, string) {
	t.Helper()
	dir := t.TempDir()
	i := &impl{conn: map[string]*engine{}}
	return i, dir
}

// TestConnectWriteAllowed 连接级只读双保险：
// WriteAllowed=false → 只读 URI + query_only；写语句被引擎拒绝（ADR-005）。
func TestConnectWriteAllowed(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	dbPath := filepath.Join(dir, "ro.db")

	// WriteAllowed=false：打开（文件已由 init 预建，避免 ping 失败）
	if err := initDB(dbPath); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	cfg := types.ConnConfig{DSN: dbPath, WriteAllowed: false}
	if err := i.Connect(ctx, "ro", cfg); err != nil {
		t.Fatalf("Connect(ro): %v", err)
	}
	e, err := i.connFor("ro")
	if err != nil {
		t.Fatalf("connFor: %v", err)
	}
	if e.writeAllowed {
		t.Fatal("writeAllowed should be false")
	}

	// 只读连接执行写语句 → 引擎拒绝
	_, werr := i.Write(ctx, types.WriteRequest{InstanceRequest: types.InstanceRequest{InstanceID: "ro"}, SQL: "INSERT INTO users (name) VALUES ('x')"})
	if werr == nil {
		t.Fatal("write on read-only connection must fail")
	}
	if pe, ok := werr.(*types.PluginError); !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("expected READONLY_VIOLATION, got %v", werr)
	}
	// 清理：关闭连接释放文件句柄（否则 TempDir RemoveAll 失败）
	if err := i.Close(ctx, "ro"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestConnectWriteAllowedTrue 写模式连接可读写（H2 等价：rwc 自动建库）。
func TestConnectWriteAllowedTrue(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	dbPath := filepath.Join(dir, "rw.db")

	cfg := types.ConnConfig{DSN: dbPath, WriteAllowed: true}
	if err := i.Connect(ctx, "rw", cfg); err != nil {
		t.Fatalf("Connect(rw): %v", err)
	}
	// 建表（写允许）
	if _, werr := i.Write(ctx, types.WriteRequest{InstanceRequest: types.InstanceRequest{InstanceID: "rw"}, SQL: "CREATE TABLE t (id INTEGER PRIMARY KEY)"}); werr != nil {
		t.Fatalf("write create table: %v", werr)
	}
	// 查询
	res, qerr := i.Query(ctx, types.QueryRequest{InstanceRequest: types.InstanceRequest{InstanceID: "rw"}, SQL: "SELECT count(*) FROM t"})
	if qerr != nil {
		t.Fatalf("query: %v", qerr)
	}
	if res.RowCount != 1 || res.Rows[0][0] != int64(0) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if err := i.Close(ctx, "rw"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestWildcardInstance 通配注册：任意 instanceID 都能命中（ADR-012）。
func TestWildcardInstance(t *testing.T) {
	ctx := context.Background()
	i, _ := newImpl(t)

	// "demo" 实例即使从未精确注册，通配 "*" 也应命中 → UNKNOWN_INSTANCE（未连接）
	_, err := i.connFor("demo")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(demo) before connect should be UNKNOWN_INSTANCE, got %v", err)
	}

	// 连接后命中通配
	dbPath := filepath.Join(t.TempDir(), "w.db")
	if err := i.Connect(ctx, "demo", types.ConnConfig{DSN: dbPath, WriteAllowed: true}); err != nil {
		t.Fatalf("Connect(demo): %v", err)
	}
	e, err := i.connFor("demo")
	if err != nil {
		t.Fatalf("connFor after connect: %v", err)
	}
	if e.db == nil {
		t.Fatal("engine db nil")
	}
	if err := i.Close(ctx, "demo"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestConnectNoDSN DSN 缺失 → BAD_ARGUMENT（fail-closed）。
func TestConnectNoDSN(t *testing.T) {
	i, _ := newImpl(t)
	err := i.Connect(context.Background(), "x", types.ConnConfig{})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("expected BAD_ARGUMENT, got %v", err)
	}
}

// TestInitDB 文件存在且可查询（initdb 语义）。
func TestInitDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.db")
	if err := initDB(path); err != nil {
		t.Fatalf("initDB: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("db file not created: %v", err)
	}
}
