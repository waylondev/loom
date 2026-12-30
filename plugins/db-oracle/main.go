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
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/sijms/go-ora/v3"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "db"
	driver     = "oracle"
	version    = "0.1.10"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）
)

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
	dsn, err := applySplitCredentials(cfg.DSN, cfg.Params)
	if err != nil {
		return err
	}
	db, err := sql.Open("oracle", dsn)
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

// applySplitCredentials 支持"URL + 用户名 + 口令分开给"（ADR-141 的 login 场景）：
// DSN 里没有口令时用 params 的 `password` 补，用户名缺失时用 `user` 补。
// 规则与其它驱动一致：**DSN 有的以 DSN 为准，params 只补空缺**。
func applySplitCredentials(dsn string, params map[string]string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", types.E(types.ErrBadArgument, err.Error())
	}
	name, pw := "", ""
	if u.User != nil {
		name = u.User.Username()
		pw, _ = u.User.Password()
	}
	changed := false
	if pw == "" {
		if p := params["password"]; p != "" {
			pw, changed = p, true
		}
	}
	if name == "" {
		if p := params["user"]; p != "" {
			name, changed = p, true
		}
	}
	if !changed {
		return dsn, nil
	}
	u.User = url.UserPassword(name, pw)
	return u.String(), nil
}

// intParam 取整数参数（缺省 0 = 不限）。
// columnTypes 取驱动自述的列类型名，与 columns 同序（ADR-083）：值归一化成 JSON 之后，
// "这列本来是 DATE / TIMESTAMP / CLOB / NUMBER 还是字符串"只有驱动知道；没给就是空串，不猜。
func columnTypes(rows *sql.Rows) []any {
	cts, err := rows.ColumnTypes()
	if err != nil {
		return []any{}
	}
	out := make([]any, 0, len(cts))
	for _, c := range cts {
		name := c.DatabaseTypeName()
		if name == "" {
			// go-ora v3.0.1 的 ColumnTypeDatabaseTypeName 是一只空壳
			// （result_set.go 里直接 return ""，真正实现被注释掉）。
			// 不对 agent 撒谎也不留白到底：能由驱动给的其它元数据
			// （DecimalSize / ColumnTypeScanType）确定的就回填，
			// 定不下来的仍是空串——"驱动没给"必须看得见，不能猜。
			name = inferOracleTypeName(c)
		}
		out = append(out, name)
	}
	return out
}

// inferOracleTypeName 在驱动不给类型名时，用精度与扫描类型回填**能确定**的部分。
//
// 判据来源（go-ora v3.0.1 result_set.go 的实际实现）：
//   - ColumnTypePrecisionScale 只对 NUMBER 返回 (precision, scale, true)
//   - ColumnTypeScanType 对 NUMBER → float64/int64、DATE/TIMESTAMP → time.Time、
//     RAW/BLOB → []byte、CHAR/VARCHAR2/CLOB → string（后者无法再细分）
//
// 因此 string/[]byte 一律留空：CHAR 与 VARCHAR2、RAW 与 BLOB 在这层不可区分，
// 猜一个会直接误导 agent 的解析决定。
func inferOracleTypeName(c *sql.ColumnType) string {
	if _, _, ok := c.DecimalSize(); ok {
		return "NUMBER"
	}
	st := c.ScanType()
	if st == nil {
		return ""
	}
	switch st.Kind() {
	case reflect.Int64, reflect.Float64, reflect.Float32:
		return "NUMBER"
	case reflect.Struct: // time.Time
		return "TIMESTAMP"
	default:
		return ""
	}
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

// norm 把扫描值归一化为 JSON 友好类型（ADR-084）。
//
// 二进制列（判据是驱动自述列类型）的值出成 `{"$b64":"..."}`：RAW/BLOB 里可能是任意字节，
// 直接 string() 交给 JSON 编码器会被替换成 U+FFFD（不可逆损坏）。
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

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	ctypes := columnTypes(rows)
	out := map[string]any{"columns": cols, "rows": []any{}, "column_types": ctypes}
	maxRows := effectiveMaxRows(params)
	truncated := false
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
		out["rows"] = append(out["rows"].([]any), row)
	}
	out["row_count"] = len(out["rows"].([]any))
	out["row_limit"] = maxRows
	out["truncated"] = truncated
	if truncated {
		out["warnings"] = []string{types.TruncRowWarning(maxRows, "行")}
	}
	return out, rows.Err()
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

// schema 返回当前用户可见的表/视图清单 + 列定义。
//
// Oracle 的自省视图是 user_tables（当前用户拥有的表）与 all_tab_columns（列）。
// 只列当前用户拥有的表/视图，避免把整个实例的表都拖出来（与 sqlplus 的
// `SELECT table_name FROM user_tables` 对齐）。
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
			"db.schema 输出超过 %d 字节上限：仅返回 %d/%d 张表，其余已省略；请用 db.query 查 user_tab_columns 精确取单表结构后再建语句",
			schemaCapBytes, len(kept), total)}
	}
	return res, rows.Err()
}

// write 执行写语句：SQL 原样交给 Oracle（DDL/DML/PL/SQL 块均支持）。
//
// Oracle 没有"多语句字符串"概念（不靠分号拼接多条独立语句），批量/事务语义
// 用 PL/SQL 块 `BEGIN … END;` 承载，由服务端执行。affected 取 ExecContext 的
// RowsAffected（单语句口径；PL/SQL 块的 affected 由服务端返回，与 sqlplus 的
// `n rows updated` 一致）。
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

func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		_ = e.db.Close()
		delete(i.conn, instanceID)
	}
	return nil
}

// oraCode 匹配 Oracle 报错里的错误号（驱动只给文本，错误号是它的稳定标识）。
var oraCode = regexp.MustCompile(`ORA-(\d{5})`)

// queryErr 只决定 error.code，message 保留 Oracle 的原始报错文本（不加前缀、不改写）。
//
// 判定按 ORA 错误号，不猜整句话（ADR-076）：
//   - 01031 insufficient privileges → AUTHORIZATION_FAILED（认证成功、权限不足）；
//   - 01017/28000/28001 用户名口令错、账号锁定/过期 → CONNECT_FAILED（换身份才会好，
//     但语义是"连不上"）；
//   - 12xxx TNS/网络层（12154/12541/12514/12545/12560/12571）→ CONNECT_FAILED；
//   - 其余（ORA-00942 表不存在、语法错…）一律 GENERIC，原文交给 agent。
func queryErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if m := oraCode.FindStringSubmatch(msg); m != nil {
		switch m[1] {
		case "01031":
			return types.E(types.ErrAuthorizationFailed, msg)
		case "01017", "28000", "28001",
			"12154", "12514", "12541", "12545", "12560", "12571":
			return types.E(types.ErrConnectFailed, msg)
		}
	}
	if code := types.CtxCodeOf(err); code != "" {
		// 宿主时钟/信号到了，不是"连不上"：DeadlineExceeded 也满足 net.Error，必须先判
		// （ADR-077）；两种结局的判定只有一份（ADR-079）。
		return types.E(code, msg)
	}
	var ne net.Error
	if errors.As(err, &ne) {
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
					"sql": { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，Oracle 方言）" },
						"max_rows": { "type": "integer", "minimum": 0, "default": 1000, "description": "最多返回的行数；缺省 1000，显式 0=不限；达到上限时 truncated=true（ADR-087）" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应 SQL 占位符（Oracle 用 :1,:2…）；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL/PL-SQL 块（返回 affected 形态：DML/DDL/DCL 均可）" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应占位符 :1,:2…；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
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
						"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述（行数上限；Oracle 驱动本版本不支持 max_bytes），宿主会提升到信封 warnings（ADR-090/116）" }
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
									"type": { "type": "string", "description": "驱动自述的列类型（Oracle 是 DATA_TYPE 文本）" }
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

// defaultMaxRows 是未显式给 max_rows 时的默认行数上限（ADR-087）。
//
// 理由：agent 拿到十万行 JSON 会把上下文撑爆，而"不声不响截断"又是撒谎。
// 所以给一个保守默认上限 + 如实标注 truncated/row_limit；显式 max_rows=0 仍表示不限。
const defaultMaxRows = 1000

// effectiveMaxRows 区分"没给"与"显式给 0"：前者落到默认上限，后者不限。
func effectiveMaxRows(params map[string]any) int {
	if _, ok := params["max_rows"]; ok {
		return intParam(params, "max_rows")
	}
	return defaultMaxRows
}
