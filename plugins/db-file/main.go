// Command loom-plugin-db-file 是文件型嵌入式 SQL 库插件（ADR-012）。
//
// 能力：
//   - db.query / db.write / db.schema
//   - 引擎：modernc.org/sqlite（纯 Go、CGO_ENABLED=0）；单文件持久化、嵌入式。
//   - 完整客户端：驱动支持什么就执行什么。SQL 原样交给驱动（不切分、不改写、
//     不预设只读），多语句/复合语句（触发器体、匿名块）语义完全由驱动决定。
//   - 权限由数据库文件自身的权限（以及 SQLite 的 query_only/只读权限）决定，
//     插件与宿主都不做二次授权判定。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用）
//   - initdb <path>：建库文件 + 样例表
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
	_ "modernc.org/sqlite"
)

const (
	kind       = "db"
	driver     = "file"
	version    = "0.1.0"
	sdkVersion = "0.1.0"
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
}

// engine 是每 instance 的连接。
type engine struct {
	db *sql.DB
}

// impl 是 db 能力实现（通配实例 "*"，ADR-012：单进程服务任意多实例）。
// per-instance 连接表由插件自管（ADR-010：每 instance 独立连接/ConnConfig）。
type impl struct {
	mu   sync.Mutex
	conn map[string]*engine
}

// connFor 取 instance 连接（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) connFor(instanceID string) (*engine, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.conn[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return e, nil
}

// dsnURI 构造 sqlite URI：单文件、文件不存在则自动创建（嵌入式单文件语义，
// 与 sqlite3 CLI 一致）。权限不在此处表达——由文件系统权限与 SQL 层的授权决定。
func dsnURI(path string) string {
	abs := path
	if !filepath.IsAbs(path) {
		if p, err := filepath.Abs(path); err == nil {
			abs = p
		}
	}
	return "file:" + abs + "?_pragma=busy_timeout(5000)"
}

// Connect 打开 per-instance 连接（幂等可重入：重复 Connect 先关旧连接）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "dsn (sqlite 文件路径) 必须提供")
	}
	uri := dsnURI(cfg.DSN)
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return types.E(types.ErrConnectFailed, err.Error())
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return types.E(types.ErrConnectFailed, err.Error())
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		_ = old.db.Close()
	}
	i.conn[instanceID] = &engine{db: db}
	return nil
}

// rowsToResult 把 *sql.Rows 转为信封可 JSON 化的结果。
func rowsToResult(rows *sql.Rows) (*types.QueryResult, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := &types.QueryResult{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		raw := make([]any, len(cols))
		dest := make([]any, len(cols))
		for j := range raw {
			dest[j] = &raw[j]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make([]any, len(cols))
		for j, v := range raw {
			row[j] = norm(v)
		}
		out.Rows = append(out.Rows, row)
	}
	out.RowCount = len(out.Rows)
	return out, rows.Err()
}

// norm 把 sqlite 扫描值归一化为 JSON 友好的类型。
func norm(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	case nil:
		return nil
	default:
		return t
	}
}

// Query 执行 SQL 并返回结果集（db.query 与 db.write 的区别是结果形态，不是权限）。
func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx, req.SQL)
	if err != nil {
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	defer rows.Close()
	return rowsToResult(rows)
}

// Schema 返回表/视图清单 + 列定义（sqlite_master + PRAGMA table_info）。
//
// 列名与类型取自 SQLite 自身的元数据，宿主不解释、不归一化；视图也能
// 拿到列（PRAGMA table_info 对视图同样返回列清单）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx,
		`SELECT name, type FROM sqlite_master WHERE type IN ('table','view') ORDER BY name`)
	if err != nil {
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	defer rows.Close()
	res := &types.SchemaResult{Tables: []types.Table{}}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		t := types.Table{Name: name, Kind: kind}
		// 列定义属自省增强：查不到列（如某些虚拟表）不报错，降级为仅表名。
		if cols, cerr := tableColumns(ctx, e, name); cerr == nil {
			t.Columns = cols
		}
		res.Tables = append(res.Tables, t)
	}
	return res, rows.Err()
}

// tableColumns 用 PRAGMA table_info 取某表的列名+声明类型（按 cid 排序）。
func tableColumns(ctx context.Context, e *engine, table string) ([]types.Column, error) {
	// 表名来自 sqlite_master 自身，非用户输入，直接内插是安全的（sqlite 的
	// PRAGMA 不接受参数占位符）。
	rows, err := e.db.QueryContext(ctx, `PRAGMA table_info(`+quoteIdent(table)+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []types.Column
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, types.Column{Name: name, Type: typ})
	}
	return cols, rows.Err()
}

// quoteIdent 把标识符包成双引号（SQLite 标识符引用），并转义内部双引号。
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Write 执行写语句：SQL 原样交给驱动，一次 Exec。
//
// 不切分、不包事务：多语句与复合语句由驱动原生执行，与 sqlite3 CLI 行为一致。
// 需要原子性时由调用方显式 `BEGIN … COMMIT`（驱动支持，宿主不拦）。
// 语句执行失败（约束冲突/语法错误/权限拒绝）归 GENERIC(1)——不是连接问题。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	// 整串一次交给驱动（不切分、不改写、不包事务）。
	//
	// affected 不能取 r.RowsAffected()：多语句执行时 database/sql 只保留**最后一条**
	// 语句的结果（实测 `INSERT a; INSERT b` → RowsAffected()=1，而 total_changes()=2）。
	// SQLite 自己知道真实总量，用 total_changes() 的调用前后差值即可，无需切分 SQL。
	// total_changes() 是**连接级**计数，必须与 Exec 在同一连接上读，否则差值无意义。
	c, err := e.db.Conn(ctx)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	defer func() { _ = c.Close() }()

	before, haveBefore := totalChanges(ctx, c)
	r, err := c.ExecContext(ctx, req.SQL)
	if err != nil {
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	if haveBefore {
		if after, ok := totalChanges(ctx, c); ok && after >= before {
			return &types.WriteResult{Affected: int(after - before)}, nil
		}
	}
	// 退化路径：取不到计数时按驱动口径（最后一条语句）。
	n, aerr := r.RowsAffected()
	if aerr != nil {
		return &types.WriteResult{}, nil
	}
	return &types.WriteResult{Affected: int(n)}, nil
}

// totalChanges 读本连接的累计变更行数（SQLite `total_changes()`）。
func totalChanges(ctx context.Context, c *sql.Conn) (int64, bool) {
	var n int64
	if err := c.QueryRowContext(ctx, "SELECT total_changes()").Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

// Close 关闭 per-instance 连接。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		_ = e.db.Close()
		delete(i.conn, instanceID)
	}
	return nil
}

// initDB 建库文件 + 样例表（便捷子命令；日常建表走 `loom db write` 即可）。
func initDB(path string) error {
	if path == "" {
		return fmt.Errorf("initdb: 缺少 <path>")
	}
	uri := dsnURI(path)
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return err
	}
	ddl := `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	created_at TEXT DEFAULT (datetime('now'))
);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("initdb: create table: %w", err)
	}
	return nil
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "validate":
			m := manifest{
				Kind:       kind,
				Driver:     driver,
				Version:    version,
				SDKVersion: sdkVersion,
				Capabilities: []string{
					"db.query",
					"db.write",
					"db.schema",
				},
				// ADR-016：draft-07 入参 schema（宿主 loom schema <service> 合成用），
				// 是 Agent 自省契约。
				ConfigSchemas: map[string]json.RawMessage{
					"db.query": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql":   { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，如 SELECT/PRAGMA）" },
							"limit": { "type": "integer", "minimum": 1, "maximum": 10000, "default": 100 }
						},
						"additionalProperties": false
					}`),
					"db.write": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql": { "type": "string", "description": "SQL 语句（返回 affected 形态：DML/DDL/DCL/维护语句均可）" }
						},
						"additionalProperties": false
					}`),
					"db.schema": json.RawMessage(`{
						"type": "object",
						"properties": {},
						"additionalProperties": false
					}`),
				},
			}
			b, _ := json.Marshal(m)
			fmt.Println(string(b))
			return
		case "initdb":
			if err := initDB(strings.Join(os.Args[2:], " ")); err != nil {
				fmt.Fprintln(os.Stderr, "initdb failed:", err)
				os.Exit(1)
			}
			fmt.Println(`{"ok":true,"result":{"initdb":true}}`)
			return
		}
	}

	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{
		// 通配实例（ADR-012）：单进程服务任意多 instance；per-instance 连接表自管
		"*": &impl{conn: map[string]*engine{}},
	})
}
