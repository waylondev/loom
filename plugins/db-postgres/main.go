// Command loom-plugin-db-postgres 是 PostgreSQL 数据库插件（M3 第一方驱动）。
//
// 能力：db.query / db.write / db.schema（manifest guard.sql_param=sql，guard.dialect=postgres）。
//
// 连接级只读双保险（ADR-005 / 05 §1.5）：
//   - 宿主把策略结论 `ConnConfig.WriteAllowed` 交给插件（N5：插件只得到结论）；
//   - WriteAllowed=false 时，本插件在**连接参数**上强制
//     `default_transaction_read_only=on`——即便宿主守卫被绕过，PG 会话本身拒绝 DML。
//     （PG 的该参数对 DDL 不设防，DDL 由宿主第一道 AST 防线拒绝，05 §1.5 引擎限定。）
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - ping：按 instance 配置连通性自检（可选运维用途，不经宿主）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "db"
	driver     = "postgres"
	version    = "0.1.0"
	sdkVersion = "0.1.0"

	// manifest guard.sql_param：SQL 文本所在参数名（05 §1.1，fail-closed 必填）。
	sqlParam = "sql"
	// manifest guard.dialect（ADR-013）：走 SQL 分类器（PG 方言）。
	dialect = "postgres"
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
	Guard         guardDecl                  `json:"guard"`
}

type guardDecl struct {
	SQLParam string `json:"sql_param"`
	Dialect  string `json:"dialect,omitempty"`
}

// conn 是单 instance 的连接句柄。
type conn struct {
	c            *pgx.Conn
	writeAllowed bool
}

// impl 是 db 能力实现（通配实例 "*"，ADR-012；per-instance 连接表自管，ADR-010）。
type impl struct {
	mu    sync.Mutex
	conns map[string]*conn
}

// Connect 建立 per-instance 连接（幂等可重入：重复 Connect 先关旧连接）。
//
// 连接参数来源（ADR-018）：DSN 为主，`Params` 携带 instance.config 的平面化键
// （sslmode / connect_timeout / application_name / options …）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	pc, err := buildConnConfig(cfg)
	if err != nil {
		return err
	}
	c, err := pgx.ConnectConfig(ctx, pc)
	if err != nil {
		return types.E(types.ErrConnectFailed, "db-postgres: connect failed: "+sanitize(err.Error()))
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conns[instanceID]; ok {
		_ = old.c.Close(context.Background())
	}
	i.conns[instanceID] = &conn{c: c, writeAllowed: cfg.WriteAllowed}
	return nil
}

// buildConnConfig 组装 pgx 连接配置（含只读强制），独立成函数以便单测断言。
func buildConnConfig(cfg types.ConnConfig) (*pgx.ConnConfig, error) {
	if cfg.DSN == "" {
		return nil, types.E(types.ErrBadArgument, "db-postgres: dsn 必须提供（instance config dsn 或 credentials.dsn）")
	}
	pc, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "db-postgres: invalid dsn: "+sanitize(err.Error()))
	}
	// Params 透传（ADR-018）：DSN 承载 host/port/db/user/password 与 sslmode；
	// 其余运行期参数经 Params 提供。未知键忽略，避免把拼写错误变成连接失败。
	for k, v := range cfg.Params {
		switch strings.ToLower(k) {
		case "application_name":
			pc.RuntimeParams["application_name"] = v
		case "connect_timeout":
			if d, derr := time.ParseDuration(v + "s"); derr == nil {
				pc.ConnectTimeout = d
			}
		case "options":
			// PG 的 options 形如 "-c statement_timeout=30s"
			pc.RuntimeParams["options"] = v
		}
	}
	// 连接级只读（ADR-005 第二道防线）
	if !cfg.WriteAllowed {
		pc.RuntimeParams["default_transaction_read_only"] = "on"
	} else {
		delete(pc.RuntimeParams, "default_transaction_read_only")
	}
	return pc, nil
}

// get 取 instance 连接（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "db-postgres: no connection for instance "+instanceID)
	}
	return c, nil
}

// Query 执行只读查询。
func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rows, err := c.c.Query(ctx, req.SQL)
	if err != nil {
		return nil, queryErr("query", err)
	}
	defer rows.Close()

	out := &types.QueryResult{Columns: []string{}, Rows: [][]any{}}
	for _, fd := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, string(fd.Name))
	}
	for rows.Next() {
		vals, verr := rows.Values()
		if verr != nil {
			return nil, queryErr("scan", verr)
		}
		row := make([]any, len(vals))
		for j, v := range vals {
			row[j] = norm(v)
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("rows", err)
	}
	out.RowCount = len(out.Rows)
	return out, nil
}

// Schema 返回用户表/视图清单（information_schema）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	const q = `SELECT table_schema, table_name, table_type
FROM information_schema.tables
WHERE table_schema NOT IN ('pg_catalog','information_schema')
ORDER BY table_schema, table_name`
	rows, err := c.c.Query(ctx, q)
	if err != nil {
		return nil, queryErr("schema", err)
	}
	defer rows.Close()
	res := &types.SchemaResult{Tables: []types.Table{}}
	for rows.Next() {
		var schema, name, typ string
		if err := rows.Scan(&schema, &name, &typ); err != nil {
			return nil, queryErr("schema scan", err)
		}
		res.Tables = append(res.Tables, types.Table{Name: name, Schema: schema, Kind: strings.ToLower(typ)})
	}
	return res, rows.Err()
}

// Write 执行写语句（宿主策略已放行；连接只读开关再兜底）。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !c.writeAllowed {
		// 双保险：即使宿主守卫被绕过，只读会话也拒绝写（ADR-005）
		return nil, types.E(types.ErrReadOnlyViolation,
			"db-postgres: connection is read-only (WriteAllowed=false)")
	}
	// ADR-022：按宿主守卫放行的语句序列逐条执行，同一事务内 → 失败整体回滚，
	// affected 为各条之和。空 Statements 时回退为 SQL 单串执行（兼容旧宿主）。
	stmts := req.Statements
	if len(stmts) == 0 {
		stmts = []string{req.SQL}
	}
	tx, err := c.c.Begin(ctx)
	if err != nil {
		return nil, queryErr("begin tx", err)
	}
	total := 0
	for _, stmt := range stmts {
		tag, err := tx.Exec(ctx, stmt)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, queryErr("write", err)
		}
		total += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, queryErr("commit", err)
	}
	return &types.WriteResult{Affected: total}, nil
}

// Close 关闭 per-instance 连接。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if c, ok := i.conns[instanceID]; ok {
		_ = c.c.Close(ctx)
		delete(i.conns, instanceID)
	}
	return nil
}

// queryErr 把执行期错误规整为稳定 code（连接仍可用 → GENERIC；连接已坏 → CONNECT_FAILED）。
func queryErr(op string, err error) error {
	if err == nil {
		return nil
	}
	msg := sanitize(err.Error())
	if ce := err; strings.Contains(strings.ToLower(ce.Error()), "connection") {
		return types.E(types.ErrConnectFailed, "db-postgres: "+op+" failed: "+msg)
	}
	return types.E(types.ErrGeneric, "db-postgres: "+op+" failed: "+msg)
}

// norm 把 pgx 扫描值归一化为 JSON 友好类型。
func norm(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case []byte:
		return string(t)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool, string:
		return t
	default:
		// pgtype.Numeric / UUID / JSONB 等：JSON 侧退化为字符串，保证信封可序列化
		return fmt.Sprint(t)
	}
}

// sanitize 去掉错误消息里的 DSN 凭据形状（05 §3.3；SDK 侧还有一层脱敏）。
func sanitize(s string) string {
	if i := strings.Index(s, "postgres://"); i >= 0 {
		if j := strings.Index(s[i:], "@"); j > 0 {
			return s[:i] + "postgres://***@" + s[i+j+1:]
		}
	}
	return s
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		fmt.Println(string(mustJSON(manifestJSON())))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conns: map[string]*conn{}}})
}

// manifestJSON 是 manifest 的唯一来源（validate 子命令与文档同步）。
func manifestJSON() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"db.query", "db.write", "db.schema",
		},
		// ADR-016：能力入参自述（宿主 loom schema 合成 draft-07 properties）。
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql":   { "type": "string", "description": "SQL 语句（只读，PostgreSQL 方言）" },
					"limit": { "type": "integer", "minimum": 1, "maximum": 10000, "default": 100 }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "INSERT/UPDATE/DELETE/MERGE（需写策略放行）" }
				},
				"additionalProperties": false
			}`),
			"db.schema": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
		},
		Guard: guardDecl{SQLParam: sqlParam, Dialect: dialect},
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
