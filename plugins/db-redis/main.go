// Command loom-plugin-db-redis 是 Redis 数据库插件（ADR-012 流程 + ADR-013 redis 方言）。
//
// 能力：
//   - db.query / db.write / db.schema（manifest guard.sql_param=sql 必填；
//     guard.dialect=redis，ADR-013：守卫按 Redis 命令白名单分类，05 §1.3）
//   - 引擎：github.com/redis/go-redis/v9（**官方事实标准客户端**，ADR-024：
//     协议实现一律用成熟客户端，插件不自行实现 RESP 帧/解析）。
//     连接目标由 ConnConfig.DSN 指定：`redis://[user:pass@]host:port[/db]`，
//     也接受裸 `host:port`。连不上 → CONNECT_FAILED(5)，不做任何本地替代后端。
//   - 连接级只读（ADR-005 双保险）：ConnConfig.WriteAllowed=false 时插件拒绝任何写命令
//     （实现层兜底，即使守卫被绕过也拦写）。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
	"github.com/redis/go-redis/v9"
)

const (
	kind       = "db"
	driver     = "redis"
	version    = "0.2.0"
	sdkVersion = "0.1.0"

	// manifest guard.sql_param：Redis 命令文本所在参数名（宿主守卫按此取命令，05 §1.3）。
	sqlParam = "sql"
	// manifest guard.dialect（ADR-013）：本插件入参是 Redis 命令（非 SQL），
	// 宿主守卫走 Redis 白名单分类器（05 §1.3）。
	dialect = "redis"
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
	Dialect  string `json:"dialect,omitempty"` // ADR-013：db 能力文法方言
}

// engine 是每 instance 的 Redis 客户端（官方 go-redis，连接由 DSN 决定）。
type engine struct {
	cli          *redis.Client
	addr         string
	writeAllowed bool
}

// impl 是 db 能力实现（通配实例 "*"，ADR-012：单进程服务任意多实例）。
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

// Connect 按 cfg.DSN 建立真实 Redis 连接（幂等可重入；同 instance 重连换新）。
// DSN 缺失 → BAD_ARGUMENT；连不上 → CONNECT_FAILED（fail-closed，无本地替代后端）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	opt, err := parseRedisDSN(cfg.DSN)
	if err != nil {
		return types.E(types.ErrBadArgument, "db-redis: "+err.Error())
	}
	cli := redis.NewClient(opt)
	if perr := cli.Ping(ctx).Err(); perr != nil {
		_ = cli.Close()
		return types.E(types.ErrConnectFailed,
			"db-redis: ping "+opt.Addr+" failed: "+perr.Error())
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		_ = old.cli.Close()
	}
	i.conn[instanceID] = &engine{cli: cli, addr: opt.Addr, writeAllowed: cfg.WriteAllowed}
	return nil
}

// Close 关闭实例连接（SDK Session 生命周期结束）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		_ = e.cli.Close()
		delete(i.conn, instanceID)
	}
	return nil
}

// parseRedisDSN 把 DSN 解析为 go-redis 选项（ADR-024：交给官方 ParseURL）。
// 支持 `redis://` / `rediss://` URL 形态与裸 `host:port`。
func parseRedisDSN(dsn string) (*redis.Options, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, fmt.Errorf("dsn 必须提供（如 redis://127.0.0.1:6379/0）")
	}
	if strings.HasPrefix(dsn, "redis://") || strings.HasPrefix(dsn, "rediss://") {
		opt, err := redis.ParseURL(dsn)
		if err != nil {
			return nil, fmt.Errorf("invalid redis dsn %q: %w", dsn, err)
		}
		return opt, nil
	}
	return &redis.Options{Addr: dsn}, nil
}

// do 执行一条 Redis 命令行（如 `GET foo`、`SET foo bar`）。
// 命令文本按 shell 风格切分（支持单/双引号），交由 go-redis 走真实 RESP 协议。
func (e *engine) do(ctx context.Context, cmdline string) (any, error) {
	parts, err := tokenize(cmdline)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "db-redis: "+err.Error())
	}
	if len(parts) == 0 {
		return nil, types.E(types.ErrBadArgument, "db-redis: empty command")
	}
	parts[0] = strings.ToUpper(parts[0])
	args := make([]any, len(parts))
	for i, p := range parts {
		args[i] = p
	}
	v, derr := e.cli.Do(ctx, args...).Result()
	if derr != nil {
		// key 不存在不是错误（GET 空的键 → nil）
		if errors.Is(derr, redis.Nil) {
			return nil, nil
		}
		var ne net.Error
		if errors.As(derr, &ne) {
			return nil, types.E(types.ErrConnectFailed,
				"db-redis: "+e.addr+": "+derr.Error())
		}
		return nil, types.E(types.ErrGeneric, "db-redis: "+derr.Error())
	}
	return v, nil
}

// tokenize 按 shell 风格切分命令行：空白分隔，单/双引号保护含空格的值，
// 双引号内支持 \" \\ 转义；未闭合引号 → 错误（fail-closed）。
func tokenize(line string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var inSingle, inDouble, quoted bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			} else if c == '\\' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			} else {
				cur.WriteByte(c)
			}
		case c == '\'':
			inSingle, quoted = true, true
		case c == '"':
			inDouble, quoted = true, true
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			if quoted || cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
				quoted = false
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote in command")
	}
	if quoted || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out, nil
}

// rowsFor 把 Redis 返回值摊平成信封 rows（列数 = 最深数组元素数）。
// go-redis 返回 string / int64 / float64 / bool / []any / nil。
func rowsFor(v any) ([]string, [][]any, int) {
	switch tv := v.(type) {
	case nil:
		return []string{"value"}, [][]any{{nil}}, 1
	case []any:
		// 顶层数组：每个元素一行；元素仍是数组则为多列行，否则单列行
		rows := [][]any{}
		width := 1
		for _, el := range tv {
			if sub, ok := el.([]any); ok {
				r := make([]any, len(sub))
				copy(r, sub)
				rows = append(rows, r)
				if len(r) > width {
					width = len(r)
				}
			} else {
				rows = append(rows, []any{el})
			}
		}
		cols := []string{"value"}
		for c := 1; c < width; c++ {
			cols = append(cols, fmt.Sprintf("value%d", c+1))
		}
		if len(rows) == 0 {
			rows = [][]any{{}}
		}
		return cols, rows, len(rows)
	default:
		return []string{"value"}, [][]any{{tv}}, 1
	}
}

// ---- 能力实现 ----

// Query 执行只读 Redis 命令（守卫已放行读命令；WriteAllowed=false 只读面）。
func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	if req.SQL == "" {
		return nil, types.E(types.ErrBadArgument, "db-redis: empty command")
	}
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	// 命令可多行（批模式）：逐行执行，行间互不影响（Redis 无隐式事务）
	lines := strings.Split(req.SQL, "\n")
	allCols := []string{}
	allRows := [][]any{}
	count := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		v, derr := e.do(ctx, ln)
		if derr != nil {
			return nil, derr
		}
		cols, rows, n := rowsFor(v)
		allCols = append(allCols, cols...)
		allRows = append(allRows, rows...)
		count += n
	}
	if count == 0 {
		return nil, types.E(types.ErrBadArgument, "db-redis: no command executed")
	}
	if len(allCols) > 0 && len(allRows) == 0 {
		allRows = [][]any{{}}
	}
	return &types.QueryResult{Columns: dedupCols(allCols), Rows: allRows, RowCount: count}, nil
}

// Write 执行写 Redis 命令（守卫已放行写命令 + 策略已放行操作）。
// 连接级只读兜底：WriteAllowed=false 时拒绝（ADR-005 双保险）。
// ADR-022：优先按 req.Statements（守卫放行的命令序列）执行，affected = 命令条数。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	if req.SQL == "" {
		return nil, types.E(types.ErrBadArgument, "db-redis: empty command")
	}
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !e.writeAllowed {
		return nil, types.E(types.ErrReadOnlyViolation,
			"db-redis: connection is read-only (WriteAllowed=false, ADR-005)")
	}
	stmts := req.Statements
	if len(stmts) == 0 {
		for _, ln := range strings.Split(req.SQL, "\n") {
			if ln = strings.TrimSpace(ln); ln != "" {
				stmts = append(stmts, ln)
			}
		}
	}
	affected := 0
	for _, cmd := range stmts {
		if _, derr := e.do(ctx, cmd); derr != nil {
			return nil, derr
		}
		affected++
	}
	return &types.WriteResult{Affected: affected}, nil
}

// Schema 返回键列表（redis：无表，键即命名空间，05 §1.3 db.schema 语义）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	e, err := i.connFor(req.InstanceID)
	if err != nil {
		return nil, err
	}
	v, derr := e.do(ctx, "KEYS *")
	if derr != nil {
		return nil, derr
	}
	tables := []types.Table{}
	if tv, ok := v.([]any); ok {
		for _, k := range tv {
			if ks, ok := k.(string); ok {
				tables = append(tables, types.Table{Name: ks, Kind: "key"})
			}
		}
	}
	return &types.SchemaResult{Tables: tables}, nil
}

// dedupCols 去重列名（多行批命令可能同名 "value"）。
func dedupCols(cols []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range cols {
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func main() {
	// 子命令：validate（宿主 registry.ReadManifest）
	if len(os.Args) > 1 && os.Args[1] == "validate" {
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
			// ADR-016：draft-07 入参 schema。syntax 参数（params 取参已由宿主守卫按
			// sql_param=sql 处理；schema 内列明 Redis 命令线协议输入契约）。
			ConfigSchemas: map[string]json.RawMessage{
				"db.query": json.RawMessage(`{
					"type": "object",
					"required": ["sql"],
					"properties": {
						"sql": { "type": "string", "description": "Redis 只读命令（白名单，如 GET/TTL/KEYS）" },
						"limit": { "type": "integer", "minimum": 1, "maximum": 10000, "default": 100 }
					},
					"additionalProperties": false
				}`),
				"db.write": json.RawMessage(`{
					"type": "object",
					"required": ["sql"],
					"properties": {
						"sql": { "type": "string", "description": "Redis 写命令（需策略放行，如 SET/DEL）" }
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
	}

	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{
		// 通配实例（ADR-012）：单进程服务任意多 instance；per-instance 客户端自管
		"*": &impl{conn: map[string]*engine{}},
	})
}
