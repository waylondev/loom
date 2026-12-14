package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// newImpl 构造测试用 impl（临时目录）。
func newImpl(t *testing.T) (*impl, string) {
	t.Helper()
	dir := t.TempDir()
	i := &impl{conn: map[string]*engine{}}
	return i, dir
}

// invoke 便捷调用：能力名 + 参数。
func invoke(i *impl, ctx context.Context, instanceID, capability string, params map[string]any) (map[string]any, error) {
	res, err := i.Invoke(ctx, instanceID, capability, params)
	if err != nil {
		return nil, err
	}
	return res.(map[string]any), nil
}

// TestConnectAutoCreate 连接即建库（与 sqlite3 CLI 一致）：文件不存在也能连上并写。
func TestConnectAutoCreate(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	dbPath := filepath.Join(dir, "auto.db")

	if err := i.Connect(ctx, "rw", types.ConnConfig{DSN: dbPath}); err != nil {
		t.Fatalf("Connect(auto-create): %v", err)
	}
	if _, err := invoke(i, ctx, "rw", "db.write", map[string]any{"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY)"}); err != nil {
		t.Fatalf("write create table: %v", err)
	}
	res, err := invoke(i, ctx, "rw", "db.query", map[string]any{"sql": "SELECT count(*) FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res["row_count"] != 1 || res["rows"].([]any)[0].([]any)[0] != int64(0) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if err := i.Close(ctx, "rw"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestQueryMaxRows 显式 max_rows：读满即停并如实标注 truncated（ADR-061）。
func TestQueryMaxRows(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "r", types.ConnConfig{DSN: filepath.Join(dir, "r.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := invoke(i, ctx, "r", "db.write", map[string]any{
		"sql": "CREATE TABLE t (id INTEGER); INSERT INTO t VALUES (1),(2),(3)",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err := invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id", "max_rows": 2})
	if err != nil {
		t.Fatalf("query(limit): %v", err)
	}
	if res["row_count"] != 2 || res["truncated"] != true {
		t.Fatalf("max_rows=2 期望 2 行 + truncated=true，实际 %+v", res)
	}
	// ADR-116：truncated=true 必须自己说出来（warnings 非空且带下一步），不许只翻标志。
	ws, _ := res["warnings"].([]string)
	if len(ws) == 0 || !strings.Contains(ws[0], "--max-rows 0 表示不限") {
		t.Fatalf("truncated=true 但没有可行的截断自述: %+v", res)
	}
	res, err = invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id"})
	if err != nil {
		t.Fatalf("query(all): %v", err)
	}
	if res["row_count"] != 3 || res["truncated"] != false {
		t.Fatalf("不限期望 3 行 + truncated=false，实际 %+v", res)
	}
	if err := i.Close(ctx, "r"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestQueryMaxBytes 字节上限（ADR-097/116）：行数没到上限、但字节预算先耗尽时，
// 同样必须 truncated=true + 一句说清"下一条放不下"的自述。
func TestQueryMaxBytes(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "r", types.ConnConfig{DSN: filepath.Join(dir, "b.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := invoke(i, ctx, "r", "db.write", map[string]any{
		"sql": "CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('aaaa'),('bbbb'),('cccc')",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err := invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT v FROM t ORDER BY v", "max_bytes": 10})
	if err != nil {
		t.Fatalf("query(max_bytes): %v", err)
	}
	if res["truncated"] != true {
		t.Fatalf("字节预算耗尽应 truncated=true，实际 %+v", res)
	}
	ws, _ := res["warnings"].([]string)
	if len(ws) != 1 || !strings.Contains(ws[0], "--max-bytes=10") || !strings.Contains(ws[0], "分页取") {
		t.Fatalf("字节截断自述不对: %+v", res)
	}
	if err := i.Close(ctx, "r"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestQueryDefaultMaxRows 缺省行数上限（ADR-087）：
// 不给 max_rows 时按 1000 行封顶并如实标注 truncated/row_limit；显式 0 才是不限。
//
// 这条测的不是"性能"，而是 agent 的上下文预算：十万行 JSON 一发出去就是事故。
func TestQueryDefaultMaxRows(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "r", types.ConnConfig{DSN: filepath.Join(dir, "r.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := invoke(i, ctx, "r", "db.write", map[string]any{
		"sql": "CREATE TABLE t (id INTEGER); WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<1200) INSERT INTO t SELECT x FROM c",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	res, err := invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id"})
	if err != nil {
		t.Fatalf("query(default): %v", err)
	}
	if res["row_count"] != 1000 || res["truncated"] != true || res["row_limit"] != 1000 {
		t.Fatalf("缺省上限期望 1000 行 + truncated=true + row_limit=1000，实际 %+v", res)
	}

	res, err = invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id", "max_rows": 0})
	if err != nil {
		t.Fatalf("query(unlimited): %v", err)
	}
	if res["row_count"] != 1200 || res["truncated"] != false || res["row_limit"] != 0 {
		t.Fatalf("max_rows=0 期望 1200 行 + truncated=false + row_limit=0，实际 %+v", res)
	}

	res, err = invoke(i, ctx, "r", "db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id", "max_rows": 5})
	if err != nil {
		t.Fatalf("query(5): %v", err)
	}
	if res["row_count"] != 5 || res["truncated"] != true || res["row_limit"] != 5 {
		t.Fatalf("max_rows=5 期望 5 行 + truncated=true + row_limit=5，实际 %+v", res)
	}
	if err := i.Close(ctx, "r"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestQueryBinaryColumnBase64 二进制列的任意字节必须无损进 JSON（ADR-084）。
//
// 反例就在本文件的历史里：[]byte 直接 string() 时，x'00FF80FE' 会变成
// "\u0000\ufffd\ufffd\ufffd"——四个字节出去三个残缺，且不可逆。
func TestQueryBinaryColumnBase64(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "b", types.ConnConfig{DSN: filepath.Join(dir, "b.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "b")
	if _, err := invoke(i, ctx, "b", "db.write", map[string]any{
		"sql": "CREATE TABLE t (v BLOB, s TEXT); INSERT INTO t (v, s) VALUES (x'00FF80FE', 'plain')",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err := invoke(i, ctx, "b", "db.query", map[string]any{"sql": "SELECT v, s FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got, _ := res["rows"].([]any)
	if len(got) != 1 {
		t.Fatalf("rows = %+v", res["rows"])
	}
	row := got[0].([]any)
	if b, ok := types.DecodeBinaryValue(row[0]); !ok || string(b) != "\x00\xff\x80\xfe" {
		t.Fatalf("BLOB 列 = %#v，期望 {\"$b64\":\"AP+A/g==\"}（解出 00 ff 80 fe）", row[0])
	}
	if row[1] != "plain" {
		t.Fatalf("TEXT 列 = %v，期望 plain（不能被当作二进制编码）", row[1])
	}
	ct, _ := res["column_types"].([]any)
	if len(ct) != 2 || ct[0] != "BLOB" || ct[1] != "TEXT" {
		t.Fatalf("column_types = %+v，期望 [BLOB TEXT]", res["column_types"])
	}
}

// TestWriteMultiStatement 多语句整串下发：由驱动执行，affected 取驱动报告值。
func TestWriteMultiStatement(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "m", types.ConnConfig{DSN: filepath.Join(dir, "m.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "m")

	if _, err := invoke(i, ctx, "m", "db.write", map[string]any{"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 两条 INSERT 一次下发（宿主不切分）
	w, err := invoke(i, ctx, "m", "db.write", map[string]any{"sql": "INSERT INTO t (v) VALUES ('a'); INSERT INTO t (v) VALUES ('b')"})
	if err != nil {
		t.Fatalf("multi insert: %v", err)
	}
	// affected 必须是真实总和：database/sql 的 RowsAffected() 在多语句时只保留最后一条语句
	// 的计数（实测 1），插件须从 total_changes() 取差值（04 §4.1）。
	if w["affected"] != 2 {
		t.Errorf("affected = %v, want 2（多语句的真实影响行数）", w["affected"])
	}
	res, err := invoke(i, ctx, "m", "db.query", map[string]any{"sql": "SELECT count(*) FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res["rows"].([]any)[0].([]any)[0] != int64(2) {
		t.Fatalf("both statements must execute, got %v", res["rows"].([]any)[0].([]any)[0])
	}
}

// TestWriteCompoundTrigger 复合语句（BEGIN…END 块体）原样交给驱动：
// 内部的分号不得导致截断——这是宿主不做 SQL 切分的直接证据。
func TestWriteCompoundTrigger(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "c", types.ConnConfig{DSN: filepath.Join(dir, "c.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "c")

	if _, err := invoke(i, ctx, "c", "db.write", map[string]any{"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := invoke(i, ctx, "c", "db.write", map[string]any{"sql": "CREATE TRIGGER trg AFTER INSERT ON t BEGIN UPDATE t SET v='touched' WHERE id=NEW.id; END"}); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := invoke(i, ctx, "c", "db.write", map[string]any{"sql": "INSERT INTO t (v) VALUES ('orig')"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	res, err := invoke(i, ctx, "c", "db.query", map[string]any{"sql": "SELECT v FROM t"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	rows := res["rows"].([]any)
	if len(rows) != 1 || rows[0].([]any)[0] != "touched" {
		t.Fatalf("trigger must fire (v=touched), got %+v", res["rows"])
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
	if e.uri == "" {
		t.Fatal("engine uri empty")
	}
	// 惰性打开（ADR-122）：Connect 之后仍未建连，第一次取句柄才建。
	if e.db != nil {
		t.Fatal("Connect 不应提前打开文件")
	}
	if db, err := e.handle(ctx); err != nil || db == nil {
		t.Fatalf("handle(): db=%v err=%v", db, err)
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
	if _, err := invoke(i, ctx, "s", "db.write", map[string]any{"sql": "CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, score REAL)"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := invoke(i, ctx, "s", "db.write", map[string]any{"sql": "CREATE VIEW v AS SELECT id, name FROM users"}); err != nil {
		t.Fatalf("create view: %v", err)
	}

	res, err := invoke(i, ctx, "s", "db.schema", map[string]any{})
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	tables := res["tables"].([]any)
	var users, view map[string]any
	for _, tAny := range tables {
		tm := tAny.(map[string]any)
		switch tm["name"] {
		case "users":
			users = tm
		case "v":
			view = tm
		}
	}
	if users == nil {
		t.Fatalf("users table missing: %+v", tables)
	}
	// 列定义按声明顺序：id/name/score，类型为 SQLite 原生名。
	cols := users["columns"].([]any)
	want := []map[string]any{{"name": "id", "type": "INTEGER"}, {"name": "name", "type": "TEXT"}, {"name": "score", "type": "REAL"}}
	if len(cols) != len(want) {
		t.Fatalf("users columns = %+v, want %+v", cols, want)
	}
	for j := range want {
		if cols[j].(map[string]any)["name"] != want[j]["name"] || cols[j].(map[string]any)["type"] != want[j]["type"] {
			t.Fatalf("users column[%d] = %+v, want %+v", j, cols[j], want[j])
		}
	}
	// 视图也有列（PRAGMA table_info 对视图同样返回列清单）。
	if view == nil || len(view["columns"].([]any)) != 2 {
		t.Fatalf("view v should expose 2 columns, got %+v", view)
	}
}

// TestInvokeUnknownCapability 未实现的能力 → SERVICE_NOT_AVAILABLE。
func TestInvokeUnknownCapability(t *testing.T) {
	i, _ := newImpl(t)
	_, err := i.Invoke(context.Background(), "x", "db.explain", map[string]any{})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrServiceNotAvailable {
		t.Fatalf("expected SERVICE_NOT_AVAILABLE, got %v", err)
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
	out := string(buildManifest().OutputSchemas["db.schema"])
	if !strings.Contains(out, `"truncated"`) || !strings.Contains(out, `["tables", "truncated"]`) {
		t.Fatalf("db.schema output schema must declare truncated, got %s", out)
	}
}

// TestWriteMultiPartialReportsApplied（ADR-105）：多语句中途撞约束时，
// 失败信封必须带上"失败前已改了多少行"的读数——否则 agent 以为整批没做。
func TestWriteMultiPartialReportsApplied(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "p", types.ConnConfig{DSN: filepath.Join(dir, "p.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = i.Close(ctx, "p") }()
	if _, err := invoke(i, ctx, "p", "db.write", map[string]any{"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := invoke(i, ctx, "p", "db.write", map[string]any{
		"sql": "INSERT INTO t(id,v) VALUES(1,'a'); INSERT INTO t(id,v) VALUES(1,'b');",
	})
	if err == nil {
		t.Fatal("期望多语句失败")
	}
	pe := types.FromError(err)
	if !strings.Contains(pe.Message, "UNIQUE constraint failed") {
		t.Fatalf("message 必须是驱动原文，得到 %q", pe.Message)
	}
	if pe.Partial == nil {
		t.Fatal("partial 缺失：失败前已写入 1 行，不能吞掉这个读数")
	}
	if got := int(pe.Partial["applied"].(int)); got != 1 {
		t.Fatalf("partial.applied=%d want 1 (%v)", got, pe.Partial)
	}
	if pe.Partial["unit"] != "rows" || pe.Partial["rolled_back"] != false {
		t.Fatalf("partial 形状不对: %v", pe.Partial)
	}

	// 单语句失败：没有"已应用"的事实，就不该给 partial。
	_, err = invoke(i, ctx, "p", "db.write", map[string]any{
		"sql": "INSERT INTO t(id,v) VALUES(1,'dup');",
	})
	pe2 := types.FromError(err)
	if pe2.Partial != nil {
		t.Fatalf("单语句失败不应带 partial: %v", pe2.Partial)
	}
}

// TestPartialRolledBackFollowsRealTransaction（ADR-106）：调用方自己开了事务、
// 中途失败时，信封不能再说 rolled_back:false——那些行会随连接关闭被回滚，库里是 0。
func TestPartialRolledBackFollowsRealTransaction(t *testing.T) {
	ctx := context.Background()
	i, dir := newImpl(t)
	if err := i.Connect(ctx, "tx", types.ConnConfig{DSN: filepath.Join(dir, "tx.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = i.Close(ctx, "tx") }()
	if _, err := invoke(i, ctx, "tx", "db.write", map[string]any{"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY)"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := invoke(i, ctx, "tx", "db.write", map[string]any{
		"sql": "BEGIN; INSERT INTO t(id) VALUES(9400); INSERT INTO t(id) VALUES(9400); COMMIT;",
	})
	if err == nil {
		t.Fatal("期望唯一约束冲突")
	}
	pe := types.FromError(err)
	if pe.Partial == nil {
		t.Fatalf("应带 partial: %#v", pe)
	}
	if pe.Partial["rolled_back"] != true {
		t.Fatalf("显式事务已回滚，rolled_back 必须为 true，得到 %v", pe.Partial)
	}
	// 库里的真实结局必须与信封一致：0 行。
	res, qerr := invoke(i, ctx, "tx", "db.query", map[string]any{"sql": "SELECT count(*) FROM t WHERE id = 9400"})
	if qerr != nil {
		t.Fatalf("query: %v", qerr)
	}
	if n := res["rows"].([]any)[0].([]any)[0]; n != int64(0) {
		t.Fatalf("库里应剩 0 行（回滚），实际 %v", n)
	}
}
