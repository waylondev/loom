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

// TestConnectAutoCreate 连接即建库（与 sqlite3 CLI 一致）：文件不存在也能连上并写。
func TestConnectAutoCreate(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	dbPath := filepath.Join(dir, "auto.db")

	if err := i.Connect(ctx, "rw", types.ConnConfig{DSN: dbPath}); err != nil {
		t.Fatalf("Connect(auto-create): %v", err)
	}
	if _, werr := i.Write(ctx, types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "rw"},
		SQL:             "CREATE TABLE t (id INTEGER PRIMARY KEY)",
	}); werr != nil {
		t.Fatalf("write create table: %v", werr)
	}
	res, qerr := i.Query(ctx, types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "rw"}, SQL: "SELECT count(*) FROM t",
	})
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

// TestWriteMultiStatement 多语句整串下发：由驱动执行，affected 取驱动报告值。
func TestWriteMultiStatement(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	req := func(sql string) types.WriteRequest {
		return types.WriteRequest{InstanceRequest: types.InstanceRequest{InstanceID: "m"}, SQL: sql}
	}
	if err := i.Connect(ctx, "m", types.ConnConfig{DSN: filepath.Join(dir, "m.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "m")

	if _, err := i.Write(ctx, req("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 两条 INSERT 一次下发（宿主不切分）
	w, err := i.Write(ctx, req("INSERT INTO t (v) VALUES ('a'); INSERT INTO t (v) VALUES ('b')"))
	if err != nil {
		t.Fatalf("multi insert: %v", err)
	}
	// affected 必须是真实总和：database/sql 的 RowsAffected() 在多语句时只保留最后一条语句
	// 的计数（实测 1），插件须从 total_changes() 取差值（04 §4.1）。
	if w.Affected != 2 {
		t.Errorf("affected = %d, want 2（多语句的真实影响行数）", w.Affected)
	}
	res, err := i.Query(ctx, types.QueryRequest{InstanceRequest: types.InstanceRequest{InstanceID: "m"}, SQL: "SELECT count(*) FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res.Rows[0][0] != int64(2) {
		t.Fatalf("both statements must execute, got %v", res.Rows[0][0])
	}
}

// TestWriteCompoundTrigger 复合语句（BEGIN…END 块体）原样交给驱动：
// 内部的分号不得导致截断——这是宿主不做 SQL 切分的直接证据。
func TestWriteCompoundTrigger(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	req := func(sql string) types.WriteRequest {
		return types.WriteRequest{InstanceRequest: types.InstanceRequest{InstanceID: "c"}, SQL: sql}
	}
	if err := i.Connect(ctx, "c", types.ConnConfig{DSN: filepath.Join(dir, "c.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "c")

	if _, err := i.Write(ctx, req("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := i.Write(ctx, req("CREATE TRIGGER trg AFTER INSERT ON t BEGIN UPDATE t SET v='touched' WHERE id=NEW.id; END")); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := i.Write(ctx, req("INSERT INTO t (v) VALUES ('orig')")); err != nil {
		t.Fatalf("insert: %v", err)
	}
	res, err := i.Query(ctx, types.QueryRequest{InstanceRequest: types.InstanceRequest{InstanceID: "c"}, SQL: "SELECT v FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "touched" {
		t.Fatalf("trigger must fire (v=touched), got %+v", res.Rows)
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
	if err := i.Connect(ctx, "demo", types.ConnConfig{DSN: dbPath}); err != nil {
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

// TestSchemaColumns db.schema 返回列定义（PRAGMA table_info），列名与声明类型取自 SQLite 自身。
func TestSchemaColumns(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "s", types.ConnConfig{DSN: filepath.Join(dir, "s.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "s")
	req := func(sql string) types.WriteRequest {
		return types.WriteRequest{InstanceRequest: types.InstanceRequest{InstanceID: "s"}, SQL: sql}
	}
	if _, err := i.Write(ctx, req("CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, score REAL)")); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := i.Write(ctx, req("CREATE VIEW v AS SELECT id, name FROM users")); err != nil {
		t.Fatalf("create view: %v", err)
	}

	res, err := i.Schema(ctx, types.SchemaRequest{InstanceRequest: types.InstanceRequest{InstanceID: "s"}})
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	var users, view *types.Table
	for idx := range res.Tables {
		switch res.Tables[idx].Name {
		case "users":
			users = &res.Tables[idx]
		case "v":
			view = &res.Tables[idx]
		}
	}
	if users == nil {
		t.Fatalf("users table missing: %+v", res.Tables)
	}
	// 列定义按声明顺序：id/name/score，类型为 SQLite 原生名。
	want := []types.Column{{Name: "id", Type: "INTEGER"}, {Name: "name", Type: "TEXT"}, {Name: "score", Type: "REAL"}}
	if len(users.Columns) != len(want) {
		t.Fatalf("users columns = %+v, want %+v", users.Columns, want)
	}
	for j := range want {
		if users.Columns[j] != want[j] {
			t.Fatalf("users column[%d] = %+v, want %+v", j, users.Columns[j], want[j])
		}
	}
	// 视图也有列（PRAGMA table_info 对视图同样返回列清单）。
	if view == nil || len(view.Columns) != 2 {
		t.Fatalf("view v should expose 2 columns, got %+v", view)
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
