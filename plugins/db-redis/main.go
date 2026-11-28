// Command loom-plugin-db-redis 是内存 Redis 数据库插件（ADR-012 流程 + ADR-013 redis 方言）。
//
// 能力：
//   - db.query / db.write / db.schema（manifest guard.sql_param=sql，H2 fail-closed；
//     guard.dialect=redis，ADR-013：守卫按 Redis 命令白名单分类，05 §1.3）
//   - 引擎：github.com/alicebob/miniredis/v2（内存 Redis，RESP 协议真实、零外部服务）。
//     本插件用于**协议级 E2E 验证**——连接/命令走真实 RESP 协议，验证"新驱动 = 新增
//     插件 + 自述方言，宿主零改动"的架构命题（ADR-012/013/015）。
//   - 连接级只读（ADR-005 双保险）：ConnConfig.WriteAllowed=false 时插件拒绝任何写命令
//     （实现层兜底，即使守卫被绕过也拦写）。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/alicebob/miniredis/v2"
	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "db"
	driver     = "redis"
	version    = "0.1.0"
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

// engine 是每 instance 的内存 Redis 服务器（服务端）+ RESP 客户端（真实协议）。
type engine struct {
	srv          *miniredis.Miniredis // 内存 Redis 后端（RESP 协议真实）
	conn         net.Conn             // 到 srv.Addr() 的 RESP 连接
	rd           *bufio.Reader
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

// Connect 创建 per-instance 内存 Redis 服务器 + RESP 客户端（幂等可重入）。
// cfg.DSN 可以是任意占位（本插件无外部地址；mem 服务器自持）。WriteAllowed 来自
// 宿主策略计算（ADR-005）：false → 插件拒绝写命令（连接级只读兜底）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	srv, err := miniredis.Run() // 起内存 TCP server（服务器语义真实）
	if err != nil {
		return types.E(types.ErrConnectFailed, "db-redis: start mem server: "+err.Error())
	}
	conn, err := net.Dial("tcp", srv.Addr()) // 真实 RESP 协议连接
	if err != nil {
		srv.Close()
		return types.E(types.ErrConnectFailed, "db-redis: dial "+srv.Addr()+": "+err.Error())
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		old.srv.Close()
		if old.conn != nil {
			old.conn.Close()
		}
	}
	i.conn[instanceID] = &engine{srv: srv, conn: conn, rd: bufio.NewReader(conn), writeAllowed: cfg.WriteAllowed}
	return nil
}

// Close 关闭实例连接（SDK Session 生命周期结束）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		e.srv.Close()
		if e.conn != nil {
			e.conn.Close()
		}
		delete(i.conn, instanceID)
	}
	return nil
}

// respFrame 把命令 + 参数 编码为 RESP 数组帧（客户端写入）。
func respFrame(parts []string) []byte {
	var b []byte
	b = append(b, []byte(fmt.Sprintf("*%d\r\n", len(parts)))...)
	for _, p := range parts {
		b = append(b, []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(p), p))...)
	}
	return b
}

// respRead 读一个 RESP 回复（支持 + - : $ *；递归解析数组）。
func (e *engine) respRead() (any, error) {
	line, err := e.rd.ReadString('\n')
	if err != nil {
		return nil, types.E(types.ErrGeneric, "db-redis: read RESP: "+err.Error())
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, types.E(types.ErrGeneric, "db-redis: empty RESP line")
	}
	switch line[0] {
	case '+':
		return line[1:], nil // 简单字符串（如 OK）
	case ':':
		n, err := strconv.ParseInt(line[1:], 10, 64)
		if err != nil {
			return nil, types.E(types.ErrGeneric, "db-redis: bad RESP int "+line)
		}
		return n, nil
	case '-':
		return nil, types.E(types.ErrGeneric, "redis error: "+line[1:])
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, types.E(types.ErrGeneric, "db-redis: bad RESP bulk len "+line)
		}
		if n == -1 {
			return nil, nil // nil bulk（GET 缺失键）
		}
		buf := make([]byte, n+2) // +CRLF
		if _, err := io.ReadFull(e.rd, buf); err != nil {
			return nil, types.E(types.ErrGeneric, "db-redis: read RESP bulk: "+err.Error())
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, types.E(types.ErrGeneric, "db-redis: bad RESP array len "+line)
		}
		if n == -1 {
			return nil, nil
		}
		arr := make([]any, 0, n)
		for i := 0; i < n; i++ {
			el, err := e.respRead()
			if err != nil {
				return nil, err
			}
			arr = append(arr, el)
		}
		return arr, nil
	}
	return nil, types.E(types.ErrGeneric, "db-redis: unknown RESP type "+line)
}

// do 经真实 RESP 协议执行单条 Redis 命令。
// 命令串按空白切词（引号内空格不受支持——Redis 客户端 argv 拆分）。
func (e *engine) do(cmdline string) (any, error) {
	parts := strings.Fields(cmdline)
	if len(parts) == 0 {
		return nil, types.E(types.ErrBadArgument, "db-redis: empty command")
	}
	cmd := strings.ToUpper(parts[0])
	parts[0] = cmd
	if _, err := e.conn.Write(respFrame(parts)); err != nil {
		return nil, types.E(types.ErrConnectFailed, "db-redis: write RESP: "+err.Error())
	}
	return e.respRead()
}

// rowsFor 把 RESP 值摊平成信封 rows（列数 = 最深数组元素数；miniredis.Do 返回
// string / int64 / []any 等）。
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
	// 命令可多行（批模式）：逐行执行，行间互不影响（miniredis 无事务语义）
	lines := strings.Split(req.SQL, "\n")
	allCols := []string{}
	allRows := [][]any{}
	count := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		v, derr := e.do(ln)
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
	lines := strings.Split(req.SQL, "\n")
	affected := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if _, derr := e.do(ln); derr != nil {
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
	v, derr := e.do("KEYS *")
	if derr != nil {
		return nil, derr
	}
	tables := []types.Table{}
	switch tv := v.(type) {
	case []any:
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
			Guard: guard{SQLParam: sqlParam, Dialect: dialect}, // H2 fail-closed + ADR-013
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
		// 通配实例（ADR-012）：单进程服务任意多 instance；per-instance mem 服务器自管
		"*": &impl{conn: map[string]*engine{}},
	})
}
