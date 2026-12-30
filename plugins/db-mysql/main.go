// Command loom-plugin-db-mysql 是 MySQL 数据库插件（M3 第一方驱动）。
//
// 能力：db.query / db.write / db.schema。
//
// 完整客户端：SQL 原样交给 MySQL（不切分、不改写、不预设只读），与 mysql CLI 一致。
// DSN 也原样交给驱动，插件不改用户连接串（ADR-099）：多语句放行需要用户在 DSN 里显式
// 写 `multiStatements=true`（go-sql-driver 默认禁多语句，是驱动层的注入防护默认值）；
// 没写就是驱动语义——多语句按驱动方式失败，错误原文如实返回。
//
// 权限由 MySQL 账号（GRANT）决定，插件与宿主都不做二次授权判定。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "db"
	driver     = "mysql"
	version    = "0.1.14"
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
type engine struct {
	db *sql.DB
}

// impl 是 db 能力实现（通配实例 "*"，ADR-012；per-instance 连接表自管，ADR-010）。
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

// Connect 打开 per-instance 连接（幂等可重入：重复 Connect 先关旧连接）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "dsn 必须提供（instance config dsn 或 credentials.dsn）")
	}
	dsn, err := applySplitCredentials(cfg)
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", dsn)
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

// applySplitCredentials 支持"URL + user + password 分开给"（ADR-141 的 login 场景）：
// 规则与其它驱动一致：DSN 里有的以 DSN 为准，params/credentials 只补空缺。
// 口令因此能走密钥存处，不落 argv、不落 config 明文。
func applySplitCredentials(cfg types.ConnConfig) (string, error) {
	mc, err := mysql.ParseDSN(cfg.DSN)
	if err != nil {
		return "", types.E(types.ErrBadArgument, err.Error())
	}
	changed := false
	if mc.Passwd == "" {
		if pw := cfg.Params["password"]; pw != "" {
			mc.Passwd = pw
			changed = true
		}
	}
	if u := cfg.Params["user"]; u != "" && mc.User == "" {
		mc.User = u
		changed = true
	}
	if !changed {
		return cfg.DSN, nil // 原样返回：不让 FormatDSN 改写用户写的 DSN
	}
	return mc.FormatDSN(), nil
}

// intParam 取整数参数（缺省 0 = 不限）。
// columnTypes 取驱动自述的列类型名，与 columns 同序（ADR-083）：值归一化成 JSON 之后，
// "这列本来是 DATETIME / JSON / BLOB 还是普通文本"只有驱动知道；驱动没给就是空串，不猜。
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

// norm 把 database/sql 扫描值归一化为 JSON 友好类型（ADR-084）。
//
// 二进制列（判据是驱动自述列类型，不是 Go 类型）的值出成 `{"$b64":"..."}`：字节里可能有
// NUL、0xFF、非法 UTF-8，直接 string() 交给 JSON 编码器会被替换成 U+FFFD（不可逆损坏）。
// 注意 go-sql-driver 对**文本列**也返回 []byte——所以"是 []byte"不能当二进制判据。
func norm(v any, typeName string) any {
	switch t := v.(type) {
	case []byte:
		if types.IsBinaryValue(typeName, t) {
			return types.BinaryValue(t)
		}
		return string(t)
	case nil:
		return nil
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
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
	// 绑定参数（ADR-082）：契约问题先判完再连库。
	args, pErr := types.BindArgs(params[types.ParamName])
	if pErr != nil {
		return nil, pErr
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, queryErr(err)
	}
	defer rows.Close()
	return rowsToResult(rows, effectiveMaxRows(params), effectiveMaxBytes(params))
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

// rowsToResult 把结果集转为信封形态；maxRows>0 时读满即停并标注 truncated（ADR-061）。
//
// 多语句语义对齐 mysql CLI（ADR-095）：驱动给出几组结果集就返回几组。
// 首个结果集占顶层字段（单语句时形状完全不变），多于一组时另附
// result_set_count / result_sets。MySQL 驱动支持 NextResultSet，
// 所以 `select 1; select 2` 不会再出现"只回第一条、ok=true"的假成功。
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
		appendWarning(out, types.TruncRowWarning(maxRows, "行"))
	}
	return out, nil
}

// table 是 schema 结果里的一张表（本地结构，ADR-041 下不再用 types.Table）。
type table struct {
	Name    string
	Kind    string
	Columns []column
}

// column 是表的一列自省信息（本地结构，ADR-041 下不再用 types.Column）。
type column struct {
	Name string
	Type string
}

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

// schema 返回表/视图清单 + 列定义（information_schema.tables JOIN columns）。
func (i *impl) schema(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// 只列当前 schema 下的表/视图（information_schema 按连接默认库过滤）。
	const q = `SELECT t.table_name, t.table_type, COALESCE(c.column_name,''), COALESCE(c.column_type,'')
FROM information_schema.tables t
LEFT JOIN information_schema.columns c
       ON c.table_schema = t.table_schema AND c.table_name = t.table_name
WHERE t.table_schema = DATABASE()
ORDER BY t.table_name, c.ordinal_position`
	rows, err := e.db.QueryContext(ctx, q)
	if err != nil {
		return nil, queryErr(err)
	}
	defer rows.Close()
	tables := []table{}
	idx := map[string]int{}
	for rows.Next() {
		var name, typ, colName, colType string
		if err := rows.Scan(&name, &typ, &colName, &colType); err != nil {
			return nil, err
		}
		ti, ok := idx[name]
		if !ok {
			ti = len(tables)
			idx[name] = ti
			tables = append(tables, table{Name: name, Kind: strings.ToLower(typ)})
		}
		if colName != "" {
			tables[ti].Columns = append(tables[ti].Columns, column{Name: colName, Type: colType})
		}
	}
	// 转成 JSON 友好形态：tables → []any（每表 map + columns 数组）。
	out := make([]any, 0, len(tables))
	for _, t := range tables {
		m := map[string]any{"name": t.Name, "kind": t.Kind}
		cols := make([]any, 0, len(t.Columns))
		for _, c := range t.Columns {
			cols = append(cols, map[string]any{"name": c.Name, "type": c.Type})
		}
		m["columns"] = cols
		out = append(out, m)
	}
	kept, total, cut := trimTables(out)
	res := map[string]any{"tables": kept, "truncated": cut}
	if cut {
		res["warnings"] = []string{fmt.Sprintf(
			"db.schema 输出超过 %d 字节上限：仅返回 %d/%d 张表，其余已省略；请用 db.query 查 information_schema 精确取单表结构后再建语句",
			schemaCapBytes, len(kept), total)}
	}
	return res, rows.Err()
}

// write 执行写语句：SQL 原样交给 MySQL，一次 Exec（multiStatements=true）。
//
// affected 不能取 ExecContext 返回的 sql.Result.RowsAffected()：多语句时
// go-sql-driver 只保留**最后一条**语句的结果（`INSERT a; INSERT b` → 只回末条的
// 1，而非 2）。驱动其实为每条语句都记了 affected（mysql.Result.AllRowsAffected），
// 但要用 sql.Conn.Raw 下探到 sqldriver.Execer 才能拿到——这与 SQLite 的
// total_changes 差值、PG 的 ReadAll 累加是同构的第三种取法，都不切分 SQL。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	sqlText, _ := params["sql"].(string)
	if sqlText == "" {
		return nil, types.E(types.ErrBadArgument, "sql 必须提供非空语句")
	}
	args, pErr := types.BindArgs(params[types.ParamName])
	if pErr != nil {
		return nil, pErr
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}

	// 优先走 Raw：拿 mysql.Result.AllRowsAffected()（逐条语句的真实变更行数之和）。
	// 带 params 时必须跳过 Raw：driver.Execer 这条通道只收语句串，参数无处安放——
	// 走了它等于把 params 静默丢掉（§2.1）。绑定路径按单条语句的 RowsAffected 报。
	if len(args) == 0 {
		affected, ok, execErr := i.rawAffected(ctx, e, sqlText)
		// execErr != nil 表示语句**已经被驱动执行过并失败**（ADR-107）：这里绝不能
		// 再退化到 ExecContext 重跑一遍——那会把失败批里已生效的前几条语句再执行
		// 一次（真 MySQL 上会把 1 行写成 2 行）。只有"驱动没有 Raw 通道"
		// （ok=false, execErr=nil）才降级。
		if execErr != nil {
			return nil, queryErr(execErr)
		}
		if ok {
			return map[string]any{"affected": int(affected)}, nil
		}
	}

	// 退化路径：Raw 不可用时按驱动口径（末条语句）。
	result, err := e.db.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return nil, queryErr(err)
	}
	affected := int64(0)
	if result != nil {
		if n, aerr := result.RowsAffected(); aerr == nil {
			affected = n
		}
	}
	return map[string]any{"affected": int(affected)}, nil
}

// rawAffected 用 sql.Conn.Raw 下探 sqldriver.Execer，取 mysql.Result.AllRowsAffected
// 之和。返回值三态（ADR-107）：
//   - (sum, true, nil) ：执行成功，sum 是逐条语句的 affected 之和；
//   - (0, false, nil)  ：驱动没有 sqldriver.Execer 通道，调用方可以退化到 ExecContext；
//   - (0, false, err)  ：语句**已经被执行过并失败**，调用方不得重跑（否则重复写入）。
func (i *impl) rawAffected(ctx context.Context, e *engine, sqlText string) (int64, bool, error) {
	c, err := e.db.Conn(ctx)
	if err != nil {
		return 0, false, nil
	}
	defer func() { _ = c.Close() }()

	var sum int64
	ok := false
	var execErr error
	rawErr := c.Raw(func(dc any) error {
		ex, isExecer := dc.(sqldriver.Execer)
		if !isExecer {
			return nil
		}
		res, err := ex.Exec(sqlText, nil)
		if err != nil {
			execErr = err
			// ADR-107：失败后在同一条连接上回滚，避免把"未结束的事务"留给连接池的
			// 下一个使用方（MySQL 里 BEGIN 之后失败，会话可能仍停在事务中）。
			_, _ = ex.Exec("ROLLBACK", nil)
			return err
		}
		// mysql.Result 暴露 AllRowsAffected：逐条语句的真实 affected。
		if mr, is := res.(interface{ AllRowsAffected() []int64 }); is {
			for _, n := range mr.AllRowsAffected() {
				sum += n
			}
			ok = true
			return nil
		}
		// 退化：单结果 RowsAffected。
		if res != nil {
			if n, aerr := res.RowsAffected(); aerr == nil {
				sum = n
				ok = true
			}
		}
		return nil
	})
	if execErr != nil {
		return 0, false, execErr
	}
	if rawErr != nil || !ok {
		return 0, false, nil
	}
	return sum, true, nil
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

// queryErr 只决定 error.code，message 保留 MySQL 的**原始报错文本**（不截断、不加前缀）。
//
// 判定只用驱动自带的类型，不猜错误文本（ADR-076）：
//   - 授权拒绝：`*mysql.MySQLError` 的错误号（GRANT 不允许这个库/表/列/操作）；
//   - 凭据不对：1045/1698（认证失败——"换身份才会好"，语义仍是连不上）；
//   - 连接已坏：`driver.ErrBadConn` 或 `net.Error`（拨号失败、超时、连接被断）；
//   - 我方 deadline 到了：`context.DeadlineExceeded` 恰好实现了 net.Error（`Timeout()==true`），
//     但它不是"连不上"——这是宿主时钟到了，必须是 `TIMEOUT`(6)。所以先于 net.Error 判。
//   - 其余（语法、约束、表不存在…）一律 `GENERIC`：那是目标系统的语义，原文交给 agent。
func queryErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// 参数个数与占位符不符（database/sql 的 `expected 1 arguments, got 2`）是调用方
	// 写错了，不是后端出错（ADR-120）。
	if v := types.BindCountViolation(err); v != nil {
		return v
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1044, 1142, 1143, 1227:
			return types.E(types.ErrAuthorizationFailed, msg)
		case 1045, 1698:
			return types.E(types.ErrConnectFailed, msg)
		}
	}
	if code := types.CtxCodeOf(err); code != "" {
		// 我方 deadline 到了 → 6；被信号打断 → 1。DeadlineExceeded 也满足 net.Error，
		// 必须先于它判（ADR-077），两种结局的判定只有一份（ADR-079）。
		return types.E(code, msg)
	}
	var ne net.Error
	if errors.Is(err, sqldriver.ErrBadConn) || errors.As(err, &ne) {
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
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"db.write"},
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，MySQL 方言）；多条语句需 DSN 显式 multiStatements=true，否则按驱动语义失败" },
						"max_rows": { "type": "integer", "minimum": 0, "default": 1000, "description": "最多返回的行数；缺省 1000，显式 0=不限；达到上限时 truncated=true（ADR-087）" },
					"max_bytes": { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按行累计）；缺省 0=不限。大文本/JSON 列会让信封涨到 MB 级，行数上限挡不住；截断时 truncated=true 且 warnings 说明原因（ADR-097）" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应 SQL 占位符（MySQL 用 ?）；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL 语句（返回 affected 形态：DML/DDL/DCL/维护语句均可）；多条语句需 DSN 显式 multiStatements=true，否则按驱动语义失败" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应占位符 ?；省略=不绑定。只接受标量 string/number/boolean/null。带参数时按单条语句报 affected（多语句请不带 params）（ADR-082）" }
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
						"row_limit": { "type": "integer", "description": "本次生效的行数上限（0=不限）" },
						"truncated": { "type": "boolean", "description": "还有后续行未返回时为 true" },
						"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述（行数上限或字节上限），宿主会提升到信封 warnings（ADR-090/116）" },
						"result_set_count": { "type": "integer", "description": "多语句时结果集总数（≥2 才出现；首组在顶层 columns/rows）（ADR-095）" },
						"result_sets": { "type": "array", "items": { "type": "object" }, "description": "第 2..n 组结果集（结构同顶层：columns/column_types/rows/row_count/truncated）；单语句时不出现（ADR-095）" }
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
									"type": { "type": "string", "description": "驱动自述的列类型（MySQL 是 COLUMN_TYPE 文本）" }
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

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "manifest marshal:", err)
		os.Exit(1)
	}
	return b
}
