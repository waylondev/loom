// Command loom-plugin-db-oracle 是 Oracle 数据库插件（M3 第一方驱动）。
//
// 能力：db.query / db.write / db.schema。
//
// 完整客户端：SQL 原样交给 Oracle（不切分、不改写、不预设只读），与 sqlplus 一致。
// 多语句/PL/SQL 块用 `BEGIN …; …; END;` 承载，语义由 Oracle 服务端决定。
//
// 驱动选择：sijms/go-ora（纯 Go、免 CGO、免 Oracle Instant Client）——保持 loom 的
// CGO_ENABLED=0 约束与可移植性（官方 godror 需 CGO + Instant Client，会破坏该约束）。
//
// 权限由 Oracle 账号（GRANT）决定，插件与宿主都不做二次授权判定。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
	_ "github.com/sijms/go-ora/v3"
)

const (
	kind       = "db"
	driver     = "oracle"
	version    = "0.1.0"
	sdkVersion = "0.1.0"
)

type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
}

type engine struct {
	db *sql.DB
}

type impl struct {
	mu   sync.Mutex
	conn map[string]*engine
}

func (i *impl) connFor(instanceID string) (*engine, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.conn[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return e, nil
}

// Connect 打开 per-instance 连接（幂等可重入）。DSN 用 go-ora 的
// oracle://user:pass@host:1521/service 形态。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "dsn 必须提供（oracle://user:pass@host:1521/service）")
	}
	db, err := sql.Open("oracle", cfg.DSN)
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

func norm(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	case nil:
		return nil
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	default:
		return t
	}
}

func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx, req.SQL)
	if err != nil {
		return nil, queryErr(err)
	}
	defer rows.Close()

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

// Schema 返回当前用户可见的表/视图清单 + 列定义。
//
// Oracle 的自省视图是 user_tables（当前用户拥有的表）与 all_tab_columns（列）。
// 只列当前用户拥有的表/视图，避免把整个实例的表都拖出来（与 sqlplus 的
// `SELECT table_name FROM user_tables` 对齐）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	// 表/视图 + 列：USER_TAB_COLUMNS 只含当前用户 schema 的表列。
	const q = `SELECT t.table_name, t.table_type, COALESCE(c.column_name,''), COALESCE(c.data_type,'')
FROM user_tables t
LEFT JOIN user_tab_columns c
       ON c.table_name = t.table_name
ORDER BY t.table_name, c.column_id`
	rows, err := e.db.QueryContext(ctx, q)
	if err != nil {
		return nil, queryErr(err)
	}
	defer rows.Close()
	res := &types.SchemaResult{Tables: []types.Table{}}
	idx := map[string]int{}
	for rows.Next() {
		var name, typ, colName, colType string
		if err := rows.Scan(&name, &typ, &colName, &colType); err != nil {
			return nil, err
		}
		ti, ok := idx[name]
		if !ok {
			ti = len(res.Tables)
			idx[name] = ti
			res.Tables = append(res.Tables, types.Table{Name: name, Kind: strings.ToLower(typ)})
		}
		if colName != "" {
			res.Tables[ti].Columns = append(res.Tables[ti].Columns, types.Column{Name: colName, Type: colType})
		}
	}
	return res, rows.Err()
}

// Write 执行写语句：SQL 原样交给 Oracle（DDL/DML/PL/SQL 块均支持）。
//
// Oracle 没有"多语句字符串"概念（不靠分号拼接多条独立语句），批量/事务语义
// 用 PL/SQL 块 `BEGIN … END;` 承载，由服务端执行。affected 取 ExecContext 的
// RowsAffected（单语句口径；PL/SQL 块的 affected 由服务端返回，与 sqlplus 的
// `n rows updated` 一致）。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	result, err := e.db.ExecContext(ctx, req.SQL)
	if err != nil {
		return nil, queryErr(err)
	}
	affected := int64(0)
	if result != nil {
		if n, aerr := result.RowsAffected(); aerr == nil {
			affected = n
		}
	}
	return &types.WriteResult{Affected: int(affected)}, nil
}

func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		_ = e.db.Close()
		delete(i.conn, instanceID)
	}
	return nil
}

func queryErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	// Oracle 连接类错误的典型形态：TNS 监听器、网络层、连接失败。
	if strings.Contains(lower, "connection") ||
		strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "refused") ||
		strings.Contains(lower, "unable to connect") ||
		strings.Contains(lower, "no listener") ||
		strings.Contains(lower, "tns:") ||
		strings.Contains(lower, "ora-12") { // ORA-12154/12541 等 TNS 网络类错误
		return types.E(types.ErrConnectFailed, msg)
	}
	return types.E(types.ErrGeneric, msg)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		fmt.Println(string(mustJSON(manifestJSON())))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conn: map[string]*engine{}}})
}

func manifestJSON() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"db.query", "db.write", "db.schema",
		},
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，Oracle 方言）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL/PL-SQL 块（返回 affected 形态：DML/DDL/DCL 均可）" }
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
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "manifest marshal:", err)
		os.Exit(1)
	}
	return b
}
