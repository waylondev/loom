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

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
	_ "modernc.org/sqlite"
)

const (
	kind       = "db"
	driver     = "file"
	version    = "0.1.8"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"` // ADR-041：能力 → draft-07 出参 schema
	// ADR-043：写路径与声明式边界由插件自述（宿主只做机制）。
	WriteCapabilities []string        `json:"write_capabilities,omitempty"`
	Boundaries        []manifestBound `json:"boundaries,omitempty"`
}

// manifestBound 是 manifest 里的一条边界声明（ADR-043）；结构与宿主 registry.Boundary 对齐。
type manifestBound struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
}

// engine 是每 instance 的连接。
//
// 惰性打开（ADR-122）：Connect 只记住 URI，第一次真正用到才 sql.Open + Ping。
// 这样"参数写错"永远比"文件打不开"先说出口——否则死 DSN 会抢在参数校验之前
// 把一次 `--params '{}'` 报成 CONNECT_FAILED，agent 会去查库而不是改参数。
type engine struct {
	uri string

	mu sync.Mutex
	db *sql.DB
}

// handle 惰性建立连接（幂等：打开过就直接返回）。
func (e *engine) handle(ctx context.Context) (*sql.DB, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.db != nil {
		return e.db, nil
	}
	db, err := sql.Open("sqlite", e.uri)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	e.db = db
	return db, nil
}

// close 关掉已建立的连接（没建立过就什么都不做）。
func (e *engine) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.db != nil {
		_ = e.db.Close()
		e.db = nil
	}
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

// Connect 记住 per-instance 连接参数（幂等可重入：重复 Connect 先关旧连接）。
//
// 只解析 DSN、构造 URI，**不打开**（ADR-122）：探测后端属于调用本身。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "dsn (sqlite 文件路径) 必须提供")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		old.close()
	}
	i.conn[instanceID] = &engine{uri: dsnURI(cfg.DSN)}
	return nil
}

// defaultMaxRows 是未显式给 max_rows 时的默认行数上限（ADR-087）。
//
// 理由：agent 拿到十万行 JSON 会把上下文撑爆，而"不声不响截断"又是撒谎。
// 所以给一个保守默认上限 + 如实标注 truncated/row_limit；显式 max_rows=0 仍表示不限
// （ADB 侧"我确实要全量"的意图必须能被表达）。
const defaultMaxRows = 1000

// effectiveMaxBytes：结果字节上限，缺省 0=不限（ADR-097）。
func effectiveMaxBytes(params map[string]any) int {
	if _, ok := params["max_bytes"]; ok {
		return intParam(params, "max_bytes")
	}
	return 0
}

// appendWarning 追加一条 warnings（不覆盖已有原因）。
func appendWarning(out map[string]any, msg string) {
	if w, ok := out["warnings"]; ok {
		if list, ok2 := w.([]string); ok2 {
			out["warnings"] = append(list, msg)
			return
		}
	}
	out["warnings"] = []string{msg}
}

// effectiveMaxRows 区分"没给"与"显式给 0"：前者落到默认上限，后者不限。
func effectiveMaxRows(params map[string]any) int {
	if _, ok := params["max_rows"]; ok {
		return intParam(params, "max_rows")
	}
	return defaultMaxRows
}

// rowsToResult 把 *sql.Rows 转为信封可 JSON 化的结果（map 形态，ADR-041）。
//
// 多语句语义对齐 sqlite3 CLI（ADR-095）：驱动给出几组结果集就返回几组，
// 首个结果集占顶层字段（形状与单语句时完全一致，向后兼容），
// 多于一组时另附 result_set_count / result_sets（按语句顺序）。
// maxRows>0 时每组建满即停并标注 truncated=true（ADR-061，显式翻页而非静默截断）。
func rowsToResult(rows *sql.Rows, maxRows, maxBytes int) (map[string]any, error) {
	first, err := readResultSet(rows, maxRows, maxBytes)
	if err != nil {
		return nil, err
	}
	// result_sets 只装"顶层没展示的后续结果集"（第 2..n 组）：
	// 首组仍是顶层 columns/rows，与单语句时的信封形状一字不差；
	// 把首组也塞进数组会与顶层字段自引用（同一 map 出现两次）。
	sets := []any{}
	for rows.NextResultSet() {
		s, rerr := readResultSet(rows, maxRows, maxBytes)
		if rerr != nil {
			return nil, rerr
		}
		sets = append(sets, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(sets) > 0 {
		first["result_set_count"] = len(sets) + 1
		first["result_sets"] = sets
	}
	return first, nil
}

// readResultSet 读**当前**一组结果集（调用前 Rows 已定位到该组）。
func readResultSet(rows *sql.Rows, maxRows, maxBytes int) (map[string]any, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	ctypes := columnTypes(rows)
	out := map[string]any{"columns": cols, "rows": []any{}, "column_types": ctypes}
	truncated := false
	used := 0
	byteCut := false
	for rows.Next() {
		if maxRows > 0 && len(out["rows"].([]any)) >= maxRows {
			truncated = true
			break
		}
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
			row[j] = norm(v, types.ColumnTypeName(ctypes, j))
		}
		rb := types.RowBytes(row)
		if maxBytes > 0 && used+rb > maxBytes {
			byteCut = true
			break
		}
		used += rb
		out["rows"] = append(out["rows"].([]any), row)
	}
	out["row_count"] = len(out["rows"].([]any))
	out["truncated"] = truncated || byteCut
	out["row_limit"] = maxRows
	if byteCut {
		appendWarning(out, types.TruncBytesWarning(maxBytes, out["row_count"].(int), used, "行"))
	}
	if truncated {
		// 与 http 插件同一标准（ADR-090/091）：截断必须自己说出来，且说清"下一步怎么办"。
		// 宿主会把 result.warnings 提升到信封 warnings（ADR-090），agent 只看信封即可。
		// 这里**不**再补一次 COUNT：那等于对任意 SQL 再执行一次，代价与副作用都不可控。
		appendWarning(out, types.TruncRowWarning(maxRows, "行"))
	}
	return out, nil
}

// columnTypes 取驱动自述的列类型名，与 columns 同序（ADR-083）。
//
// 为什么必须由驱动说、而不是插件猜：值在这一层已经被 norm 成 JSON——timestamp 变成
// RFC3339 字符串、JSONB 变成字符串、BLOB 变成 base64 字符串（ADR-084），agent 拿到
// rows 之后无法反推"这列本来是时间、文本、JSON 还是字节"——base64 串与普通文本长得一样。
// 驱动没给（表达式列、驱动不实现 DatabaseTypeName）就是空串：如实说"不知道"，
// 不拿 Go 反射类型冒充数据库类型。
func columnTypes(rows *sql.Rows) []any {
	cts, err := rows.ColumnTypes()
	if err != nil {
		return []any{}
	}
	out := make([]any, 0, len(cts))
	for _, c := range cts {
		out = append(out, c.DatabaseTypeName())
	}
	return out
}

// intParam 取整数参数（缺省 0 = 不限）。
func intParam(params map[string]any, key string) int {
	switch t := params[key].(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	default:
		return 0
	}
}

// norm 把驱动给的值搬成 JSON 能承载的形状（ADR-084）。
//
// typeName 是驱动自述的列类型名（来自 column_types，空串=驱动没说）。二进制列的值出成
// `{"$b64":"..."}`：这些字节里可能有 NUL、0xFF、非法 UTF-8，直接 string() 交给 JSON
// 编码器会被替换成 U+FFFD —— 数据在"读"这一步就被改坏且不可逆。
// 类型名说是文本时保持字符串（尊重驱动声明）；类型名缺失且字节不是合法 UTF-8 时也按
// 字节出（string() 必然损坏，见 types.IsBinaryValue）。
func norm(v any, typeName string) any {
	switch t := v.(type) {
	case []byte:
		if types.IsBinaryValue(typeName, t) {
			return types.BinaryValue(t)
		}
		return string(t)
	case nil:
		return nil
	default:
		return t
	}
}

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
//
// instanceID 是路由键（哪个实例）；params 键名与 manifest 入参 schema 一致（sql 等）。
// 能力未实现 → SERVICE_NOT_AVAILABLE。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "db.query":
		return i.query(ctx, instanceID, params)
	case "db.write":
		return i.write(ctx, instanceID, params)
	case "db.schema":
		return i.schema(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// query 执行 SQL 并返回结果集（db.query 与 db.write 的区别是结果形态，不是权限）。
func (i *impl) query(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	sqlText, _ := params["sql"].(string)
	if sqlText == "" {
		return nil, types.E(types.ErrBadArgument, "sql 必须提供非空语句")
	}
	// 绑定参数（ADR-082）：先把契约问题（坏 JSON / 嵌套值）判完再连库——
	// 参数错跟目标系统没关系，不该等连接成败才报。
	args, pErr := types.BindArgs(params[types.ParamName])
	if pErr != nil {
		return nil, pErr
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// 参数个数与占位符不符是"调用方写错了"，不是后端出错，统一归 BAD_ARGUMENT（ADR-120）。
	// SQLite 驱动对**少给**报 `missing argument with index N`（这条走下面的映射）；
	// 对**多给**它静默忽略（`select ? as a` 给 [1,2] 返回 1）——database/sql 不暴露
	// bind 参数个数，要判只能自己数问号，而 `'?'` 字面量、注释里的 ? 都会被数错，
	// 所以这里不猜（覆盖缺口见 docs/09）。
	db, herr := e.handle(ctx)
	if herr != nil {
		return nil, herr
	}
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		if v := types.BindCountViolation(err); v != nil {
			return nil, v
		}
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	defer rows.Close()
	return finishQuery(rows, sqlText, params)
}

// finishQuery 把已打开的结果集读成信封 result（含多语句自知与截断自述）。
func finishQuery(rows *sql.Rows, sqlText string, params map[string]any) (any, error) {
	res, rerr := rowsToResult(rows, effectiveMaxRows(params), effectiveMaxBytes(params))
	if rerr != nil {
		return nil, types.E(types.ErrGeneric, rerr.Error())
	}
	// SQLite 驱动不实现 RowsNextResultSet：它执行完整串，却只把**最后**一组
	// 结果集交给调用方（ADR-095）。信封因此只能给最后一组，必须自知并说出来，
	// 否则 agent 会把"只看到最后一条"误当"只有一条"。
	if _, multi := res["result_set_count"]; !multi {
		if n := types.CountStatements(sqlText); n > 1 {
			msg := fmt.Sprintf(
				"语句共 %d 条，本次只返回最后 1 个结果集（SQLite 驱动语义：前面语句的结果集由驱动丢弃）；要逐个取结果请拆成独立调用。",
				n)
			if ws, ok := res["warnings"].([]string); ok {
				res["warnings"] = append(ws, msg)
			} else {
				res["warnings"] = []string{msg}
			}
		}
	}
	return res, nil
}

// schema 返回表/视图清单 + 列定义（sqlite_master + PRAGMA table_info）。
//
// 列名与类型取自 SQLite 自身的元数据，宿主不解释、不归一化；视图也能
// 拿到列（PRAGMA table_info 对视图同样返回列清单）。
// schemaCapBytes 是 db.schema 信封的字节上限（ADR-102）。
//
// 理由：db.query 有 max_rows/max_bytes（ADR-087/097），db.schema 却没有任何上限——
// 几百张表 × 几十列的库会把信封撑到 MB 级，agent 一次全吃下去，真正要用的上下文就没了。
// 这里按表累计 JSON 字节截断，并且如实标注 truncated + warnings（不静默少给）。
const schemaCapBytes = 1 << 20

// trimTables 按 JSON 字节累计裁剪 tables，返回保留项、总数、是否截断。
//
// 第一张表无论多大都保留：至少给出一个可行动的结果；这与 db.query"单行超预算返回 0 行"
// 不同，因为 schema 里一张表就是一次可用的查询线索。
func trimTables(tables []any) ([]any, int, bool) {
	total := len(tables)
	if total == 0 {
		return tables, 0, false
	}
	kept := make([]any, 0, total)
	n := 0
	for i, t := range tables {
		b, err := json.Marshal(t)
		if err != nil {
			kept = append(kept, t)
			continue
		}
		if i > 0 && n+len(b) > schemaCapBytes {
			return kept, total, true
		}
		kept = append(kept, t)
		n += len(b)
	}
	return kept, total, false
}

func (i *impl) schema(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	db, herr := e.handle(ctx)
	if herr != nil {
		return nil, herr
	}
	rows, err := db.QueryContext(ctx,
		`SELECT name, type FROM sqlite_master WHERE type IN ('table','view') ORDER BY name`)
	if err != nil {
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	defer rows.Close()
	tables := []any{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		t := map[string]any{"name": name, "kind": kind}
		// 列定义属自省增强：查不到列（如某些虚拟表）不报错，降级为仅表名。
		if cols, cerr := tableColumns(ctx, e, name); cerr == nil && len(cols) > 0 {
			colList := make([]any, 0, len(cols))
			for _, c := range cols {
				colList = append(colList, map[string]any{"name": c.Name, "type": c.Type})
			}
			t["columns"] = colList
		}
		tables = append(tables, t)
	}
	kept, total, cut := trimTables(tables)
	res := map[string]any{"tables": kept, "truncated": cut}
	if cut {
		res["warnings"] = []string{fmt.Sprintf(
			"db.schema 输出超过 %d 字节上限：仅返回 %d/%d 张表，其余已省略；请用 db.query 查 sqlite_master/pragma_table_info 精确取单表结构后再建语句",
			schemaCapBytes, len(kept), total)}
	}
	return res, rows.Err()
}

// column 是表的一列自省信息（本地结构，ADR-041 下不再用 types.Column）。
type column struct {
	Name string
	Type string
}

// tableColumns 用 PRAGMA table_info 取某表的列名+声明类型（按 cid 排序）。
func tableColumns(ctx context.Context, e *engine, table string) ([]column, error) {
	// 表名来自 sqlite_master 自身，非用户输入，直接内插是安全的（sqlite 的
	// PRAGMA 不接受参数占位符）。
	db, herr := e.handle(ctx)
	if herr != nil {
		return nil, herr
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+quoteIdent(table)+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []column
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, column{Name: name, Type: typ})
	}
	return cols, rows.Err()
}

// quoteIdent 把标识符包成双引号（SQLite 标识符引用），并转义内部双引号。
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// write 执行写语句：SQL 原样交给驱动，一次 Exec。
//
// 不切分、不包事务：多语句与复合语句由驱动原生执行，与 sqlite3 CLI 行为一致。
// 需要原子性时由调用方显式 `BEGIN … COMMIT`（驱动支持，宿主不拦）。
// 语句执行失败（约束冲突/语法错误/权限拒绝）归 GENERIC(1)——不是连接问题。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	sqlText, _ := params["sql"].(string)
	if sqlText == "" {
		return nil, types.E(types.ErrBadArgument, "sql 必须提供非空语句")
	}
	// 绑定参数（ADR-082）：与 db.query 同一份解析（types.BindArgs），只在结果形态上分叉。
	args, pErr := types.BindArgs(params[types.ParamName])
	if pErr != nil {
		return nil, pErr
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// 整串一次交给驱动（不切分、不改写、不包事务）。
	//
	// affected 不能取 r.RowsAffected()：多语句执行时 database/sql 只保留**最后一条**
	// 语句的结果（实测 `INSERT a; INSERT b` → RowsAffected()=1，而 total_changes()=2）。
	// SQLite 自己知道真实总量，用 total_changes() 的调用前后差值即可，无需切分 SQL。
	// total_changes() 是**连接级**计数，必须与 Exec 在同一连接上读，否则差值无意义。
	db, herr := e.handle(ctx)
	if herr != nil {
		return nil, herr
	}
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	defer func() { _ = c.Close() }()

	before, haveBefore := totalChanges(ctx, c)
	r, err := c.ExecContext(ctx, sqlText, args...)
	if err != nil {
		// ADR-105：多语句中途失败时，`ok:false` 只说"这次没成"，但 SQLite 自己知道
		// 失败前已经改了多少行（total_changes 差值）。这个读数必须交给 agent——
		// 否则它以为"整批没做"，实际写了半批。
		//
		// rolled_back 必须按**真实结局**算，不能想当然写 false（ADR-106）：调用方自己
		// 写了 `BEGIN; …; COMMIT;` 时，失败会让事务停在未提交状态，而这个连接随后随
		// 进程结束关闭 → 数据库会回滚，行并没有留在库里。判定方式是把即将发生的事
		// 提前落地并读它的回答：`ROLLBACK` 成功 ⇒ 当时确有一个未提交事务（行会没），
		// 报 "cannot rollback - no transaction is active" ⇒ 自动提交模式下每条已完成
		// 语句都各自提交过（行留下了）。探测不改变结局：这条连接在本调用结束后关闭，
		// 未提交事务本来就会被回滚。
		if haveBefore {
			if after, ok := totalChanges(ctx, c); ok && after > before {
				return nil, types.EPartial(types.ErrGeneric, err.Error(), map[string]any{
					"applied":     int(after - before),
					"unit":        "rows",
					"rolled_back": rollbackPendingChanges(ctx, c),
				})
			}
		}
		return nil, types.E(types.ErrGeneric, err.Error())
	}
	if haveBefore {
		if after, ok := totalChanges(ctx, c); ok && after >= before {
			return map[string]any{"affected": int(after - before)}, nil
		}
	}
	// 退化路径：取不到计数时按驱动口径（最后一条语句）。
	n, aerr := r.RowsAffected()
	if aerr != nil {
		return map[string]any{"affected": 0}, nil
	}
	return map[string]any{"affected": int(n)}, nil
}

// totalChanges 读本连接的累计变更行数（SQLite `total_changes()`）。
func totalChanges(ctx context.Context, c *sql.Conn) (int64, bool) {
	var n int64
	if err := c.QueryRowContext(ctx, "SELECT total_changes()").Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

// rollbackPendingChanges 判断"失败前改掉的那些行"最终是否留在库里（ADR-106）。
//
// SQLite 的自动提交语义：没有显式事务时每条语句各自提交。所以只要连接此刻不在
// 事务里，已完成的语句就是**已提交**的。若连接仍在一个未提交事务里（调用方写了
// `BEGIN; …` 而没能走到 `COMMIT;`），那些行会随连接关闭被回滚。
//
// 探测方式：直接发一条 `ROLLBACK`，让数据库自己回答有没有活事务。
//   - 成功 ⇒ 有未提交事务，已回滚，行没留下 → true
//   - 报 "no transaction is active" ⇒ 不在事务里，行已提交 → false
//
// 这不是"替调用方回滚"：连接在本调用结束后就关闭，未提交事务无论如何都会被回滚，
// 提前一次 ROLLBACK 只是把同一个结局读出来。唯一副作用是错误消息里不再有未提交事务残留。
func rollbackPendingChanges(ctx context.Context, c *sql.Conn) bool {
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		return false
	}
	return true
}

// Close 关闭 per-instance 连接。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		e.close()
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

// buildManifest 是 manifest 的唯一构造点：main 的 `validate` 输出与插件侧
// golden 测试（golden_test.go）读的是同一份事实，避免"声明的"与"测的"各写一遍。
func buildManifest() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"db.query",
			"db.write",
			"db.schema",
		},
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"db.write"},
		// ADR-016：draft-07 入参 schema（宿主 loom schema <service> 合成用），
		// 是 Agent 自省契约。
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql":   { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，如 SELECT/PRAGMA）" },
								"max_rows": { "type": "integer", "minimum": 0, "default": 1000, "description": "最多返回的行数；缺省 1000，显式 0=不限；达到上限时 truncated=true（ADR-087）" },
								"max_bytes": { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按行累计）；缺省 0=不限。大文本列会撑爆信封，行数上限挡不住；截断时 truncated=true 且 warnings 说明原因（ADR-097）" },
							"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应 SQL 占位符（SQLite 用 ?）；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
						},
						"additionalProperties": false
					}`),
			"db.write": json.RawMessage(`{
						"type": "object",
						"required": ["sql"],
						"properties": {
							"sql": { "type": "string", "description": "SQL 语句（返回 affected 形态：DML/DDL/DCL/维护语句均可）" },
							"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应 SQL 占位符（SQLite 用 ?）；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
						},
						"additionalProperties": false
					}`),
			"db.schema": json.RawMessage(`{
						"type": "object",
						"properties": {},
						"additionalProperties": false
					}`),
		},
		// ADR-041：出参 schema（能力签名自述，宿主 loom schema <service> 的 output 取此）。
		OutputSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
						"type": "object",
						"properties": {
							"columns":   { "type": "array", "items": { "type": "string" } },
							"rows":      { "type": "array", "items": { "type": "array" } },
							"row_count": { "type": "integer" },
							"column_types": { "type": "array", "items": { "type": "string" }, "description": "与 columns 同序的驱动自述类型名（如 INT4/TEXT/INTEGER/VARCHAR2）；驱动未给出时是空串，agent 据此决定该列该怎么解析（ADR-083）" },
							"truncated": { "type": "boolean", "description": "还有后续行未返回时为 true（无论 max_rows 是显式还是缺省上限）" },
							"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述由宿主提升到信封 warnings 并从 result 摘除（ADR-090/091），agent 只看信封 warnings" },
							"row_limit": { "type": "integer", "description": "本次生效的行数上限（0=不限）；翻页时据此算偏移" }
						},
						"required": ["columns", "rows", "row_count"]
					}`),
			"db.write": json.RawMessage(`{
						"type": "object",
						"properties": {
							"affected": { "type": "integer" }
						},
						"required": ["affected"]
					}`),
			"db.schema": json.RawMessage(`{
						"type": "object",
						"properties": {
							"tables": { "type": "array", "items": {
								"type": "object",
								"properties": {
									"name":    { "type": "string" },
									"kind":    { "type": "string", "description": "table / view 等，由驱动自述" },
									"columns": { "type": "array", "items": {
										"type": "object",
										"properties": {
											"name": { "type": "string" },
											"type": { "type": "string", "description": "驱动自述的声明类型（SQLite 是亲和类型文本）" }
										},
										"required": ["name", "type"]
									} }
								},
								"required": ["name", "kind"]
							} },
							"truncated": { "type": "boolean", "description": "表清单因超出 1 MiB 信封上限被裁剪时为 true；warnings 写明保留数与总数（ADR-102）" }
						},
						"required": ["tables", "truncated"]
					}`),
		},
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "validate":
			b, _ := json.Marshal(buildManifest())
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
