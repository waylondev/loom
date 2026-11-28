// Command loom-plugin-db-file 是文件型嵌入式 SQL 库插件（ADR-012）。
//
// 能力：
//   - db.query / db.write / db.schema（manifest guard.sql_param=sql 必填）
//   - 引擎：modernc.org/sqlite（纯 Go、CGO_ENABLED=0）；单文件持久化、嵌入式、
//     进程内（ADR-012 决策 2：引擎选型即现有实现，属插件内部细节）。
//   - 连接级只读双保险（ADR-005）：宿主 ConnConfig.WriteAllowed=false 时以只读 URI
//     打开（mode=ro + query_only pragma），即使守卫被绕过，引擎本身拒绝写语句。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - initdb <path>：建库文件 + 样例表（DDL 被宿主守卫拒绝，建表只能走本子命令）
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

	// manifest guard.sql_param：SQL 文本所在参数名（宿主守卫按此取 SQL，05 §1.1）。
	sqlParam = "sql"
	// manifest guard.dialect（ADR-013）：本插件能力走 SQL 分类器（generic 公共面）。
	// SQLite 方言与 PG/MySQL 公共面一致（05 §1.2 已定义）；显式声明，缺省也是 generic。
	dialect = "generic"
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
	Guard         guard                      `json:"guard"`
}

type guard struct {
	SQLParam string `json:"sql_param"`
	Dialect  string `json:"dialect,omitempty"` // ADR-013：db 能力文法方言（缺省 generic）
}

// engine 是每 instance 的连接与读写开关。
type engine struct {
	db           *sql.DB
	writeAllowed bool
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

// dsnURI 构造 sqlite URI（读：mode=ro + query_only pragma；写：rwc 自动建库）。
func dsnURI(path string, writeAllowed bool) string {
	abs := path
	if !filepath.IsAbs(path) {
		if p, err := filepath.Abs(path); err == nil {
			abs = p
		}
	}
	if !writeAllowed {
		// 连接级只读（ADR-005 双保险）：引擎本身拒绝任何写语句
		return "file:" + abs + "?mode=ro&_pragma=query_only(1)"
	}
	// 写模式：文件不存在则自动创建（嵌入式单文件语义；引擎为插件内部细节，ADR-012）
	return "file:" + abs + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
}

// Connect 打开 per-instance 连接（幂等可重入：重复 Connect 先关旧连接）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "db-file: dsn (sqlite 文件路径) 必须提供")
	}
	uri := dsnURI(cfg.DSN, cfg.WriteAllowed)
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return types.E(types.ErrConnectFailed, "db-file: open "+cfg.DSN+": "+err.Error())
	}
	// 只读 URI 对不存在的文件：Ping 会失败（CONNECT_FAILED；写模式 rwc 自动建库）
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return types.E(types.ErrConnectFailed, "db-file: ping "+cfg.DSN+": "+err.Error())
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		_ = old.db.Close()
	}
	i.conn[instanceID] = &engine{db: db, writeAllowed: cfg.WriteAllowed}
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

// Query 执行读语句（守卫已保证只读；引擎侧只读连接再兜底）。
func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx, req.SQL)
	if err != nil {
		return nil, types.E(types.ErrGeneric, "db-file: query failed: "+err.Error())
	}
	defer rows.Close()
	return rowsToResult(rows)
}

// Schema 返回表/视图清单（sqlite_master）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx,
		`SELECT name, type FROM sqlite_master WHERE type IN ('table','view') ORDER BY name`)
	if err != nil {
		return nil, types.E(types.ErrGeneric, "db-file: schema query failed: "+err.Error())
	}
	defer rows.Close()
	res := &types.SchemaResult{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		res.Tables = append(res.Tables, types.Table{Name: name, Kind: kind})
	}
	return res, rows.Err()
}

// Write 执行写语句（宿主策略放行 + 连接只读开关双重把关后才会到达）。
//
// ADR-022：优先按 req.Statements（宿主守卫已放行的语句序列）逐条执行，
// 全部语句在同一事务内 → 任一失败整体回滚，affected 为各条之和。
// 空 Statements 时回退为 SQL 单串执行（向后兼容旧宿主）。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !e.writeAllowed {
		// 双保险：即使宿主守卫被绕过，只读连接也拒绝写（ADR-005）
		return nil, types.E(types.ErrReadOnlyViolation,
			"db-file: connection is read-only (WriteAllowed=false)")
	}
	stmts := req.Statements
	if len(stmts) == 0 {
		stmts = []string{req.SQL}
	}

	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, "db-file: begin tx failed: "+err.Error())
	}
	total := 0
	for _, stmt := range stmts {
		r, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			_ = tx.Rollback()
			// 语句执行失败（约束冲突/类型错误/语句非法）≠ 连接失败：归 GENERIC(1)，
			// 否则 agent 会按 CONNECT_FAILED 语义做重试（语义误导）。
			return nil, types.E(types.ErrGeneric, "db-file: write failed: "+err.Error())
		}
		if n, aerr := r.RowsAffected(); aerr == nil {
			total += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, types.E(types.ErrGeneric, "db-file: commit failed: "+err.Error())
	}
	return &types.WriteResult{Affected: total}, nil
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

// initDB 建库文件 + 样例表（独立子命令；DDL 被宿主守卫拒绝，建表只能走这里）。
func initDB(path string) error {
	if path == "" {
		return fmt.Errorf("initdb: 缺少 <path>")
	}
	uri := dsnURI(path, true)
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
				// ADR-016：draft-07 入参 schema（宿主 loom schema <service> 合成用）。
				// 守卫取参在宿主（SQL 取 self.sqlParam），configSchema 只是 Agent 自省契约。
				ConfigSchemas: map[string]json.RawMessage{
					"db.query": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql":   { "type": "string", "description": "SQL 语句（只读）" },
							"limit": { "type": "integer", "minimum": 1, "maximum": 10000, "default": 100 }
						},
						"additionalProperties": false
					}`),
					"db.write": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql": { "type": "string", "description": "SQL 语句（写，需策略放行）" }
						},
						"additionalProperties": false
					}`),
					"db.schema": json.RawMessage(`{
						"type": "object",
						"properties": {},
						"additionalProperties": false
					}`),
				},
				Guard: guard{SQLParam: sqlParam, Dialect: dialect}, // fail-closed + ADR-013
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
