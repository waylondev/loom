// Command loom-plugin-db-postgres 是 PostgreSQL 数据库插件（M3 第一方驱动）。
//
// 能力：db.query / db.write / db.schema。
//
// 完整客户端：SQL 原样交给 PG（不切分、不改写、不预设只读），与 psql 一致。
// 因此连接使用 simple protocol（PG 的 extended protocol 无法承载多语句），
// 这也正是 psql 的做法——每请求一个新进程，prepared statement 缓存没有收益。
//
// 权限由 PG 账号（GRANT / RLS / default_transaction_read_only 角色设置）决定，
// 插件与宿主都不做二次授权判定。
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
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "db"
	driver     = "postgres"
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
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
}

// conn 是单 instance 的连接句柄。
type conn struct {
	c *pgx.Conn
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
		return types.E(types.ErrConnectFailed, sanitize(err.Error()))
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conns[instanceID]; ok {
		_ = old.c.Close(context.Background())
	}
	i.conns[instanceID] = &conn{c: c}
	return nil
}

// buildConnConfig 组装 pgx 连接配置（simple protocol：整串 SQL 原样交给 PG），独立成函数以便单测断言。
func buildConnConfig(cfg types.ConnConfig) (*pgx.ConnConfig, error) {
	if cfg.DSN == "" {
		return nil, types.E(types.ErrBadArgument, "dsn 必须提供（instance config dsn 或 credentials.dsn）")
	}
	pc, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, sanitize(err.Error()))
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
	// simple protocol：让整串 SQL（多语句、DDL、PL/pgSQL 块）原样交给 PG，
	// 与 psql 一致。extended protocol 会把多语句判为非法。
	pc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	return pc, nil
}

// get 取 instance 连接（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return c, nil
}

// Query 执行 SQL 并返回结果集（db.query 与 db.write 的区别是结果形态，不是权限）。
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

// Schema 返回用户表/视图清单 + 列定义（information_schema.tables JOIN columns）。
//
// 列名与数据类型取自 PG 自身的 information_schema，宿主不解释、不归一化。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	const q = `SELECT t.table_schema, t.table_name, t.table_type,
       COALESCE(c.column_name, ''), COALESCE(c.data_type, '')
FROM information_schema.tables t
LEFT JOIN information_schema.columns c
       ON c.table_schema = t.table_schema AND c.table_name = t.table_name
WHERE t.table_schema NOT IN ('pg_catalog','information_schema')
ORDER BY t.table_schema, t.table_name, c.ordinal_position`
	rows, err := c.c.Query(ctx, q)
	if err != nil {
		return nil, queryErr("schema", err)
	}
	defer rows.Close()
	res := &types.SchemaResult{Tables: []types.Table{}}
	// 同一张表可能多行（每列一行），按 (schema,name) 归并。
	idx := map[string]int{}
	for rows.Next() {
		var schema, name, typ, colName, colType string
		if err := rows.Scan(&schema, &name, &typ, &colName, &colType); err != nil {
			return nil, queryErr("schema scan", err)
		}
		key := schema + "\x00" + name
		ti, ok := idx[key]
		if !ok {
			ti = len(res.Tables)
			idx[key] = ti
			res.Tables = append(res.Tables, types.Table{Name: name, Schema: schema, Kind: strings.ToLower(typ)})
		}
		if colName != "" {
			res.Tables[ti].Columns = append(res.Tables[ti].Columns, types.Column{Name: colName, Type: colType})
		}
	}
	return res, rows.Err()
}

// Write 执行写语句：SQL 原样交给 PG，一次 Exec（simple protocol）。
//
// 不切分、不包事务：多语句与 PL/pgSQL 块由服务端执行，与 psql 一致。
// 需要原子性时由调用方显式 `BEGIN … COMMIT`（服务端支持，宿主不拦）。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	// 整串一次交给服务端（不切分、不改写、不包事务）。
	//
	// affected 不能取 conn.Exec 的 tag：它只保留**最后一条**语句的 CommandTag。
	// simple protocol 下服务端对每条语句各回一个 CommandComplete，用 PgConn().Exec
	// 读全部结果并累加，才是整串语句的真实影响行数——无需切分 SQL（ADR-029）。
	mrr := c.c.PgConn().Exec(ctx, req.SQL)
	results, err := mrr.ReadAll()
	if err != nil {
		return nil, queryErr("write", err)
	}
	var affected int64
	for _, r := range results {
		affected += r.CommandTag.RowsAffected()
	}
	return &types.WriteResult{Affected: int(affected)}, nil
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

// queryErr 只决定 error.code（连接已坏 → CONNECT_FAILED，其余 → GENERIC），
// message 保留 PG 的原始报错文本，不加前缀、不改写。
// 唯一例外是 DSN 里的口令：sanitize 只把密文替换为 ***，其余字符逐字保留。
func queryErr(op string, err error) error {
	if err == nil {
		return nil
	}
	msg := sanitize(err.Error())
	if strings.Contains(strings.ToLower(err.Error()), "connection") {
		return types.E(types.ErrConnectFailed, msg)
	}
	return types.E(types.ErrGeneric, msg)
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
	case pgtype.Numeric:
		// NUMERIC 用 Value() 取十进制文本，避免 fmt.Sprint 把内部 big.Int/Exp 结构
		// 泄漏成 "{13500000 -2 false finite true}" 这类不可读表示。
		if s, err := t.Value(); err == nil && s != nil {
			return s
		}
		return nil
	default:
		// pgtype.UUID / JSONB 等：JSON 侧退化为字符串，保证信封可序列化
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
					"sql":   { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，PostgreSQL 方言）" },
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
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "manifest marshal:", err)
		os.Exit(1)
	}
	return b
}
