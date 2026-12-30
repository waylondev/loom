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
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "db"
	driver     = "postgres"
	version    = "0.1.16"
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
	// 分离式凭据（ADR-141 的 login 场景）：口令走密钥存处，不拼进 DSN 字符串。
	// 规则统一为"DSN 有的以 DSN 为准，params 只补空缺"——否则同一条信息两个来源，
	// 谁的优先级都得靠猜。
	if !dsnHasPassword(cfg.DSN) {
		// 注意：不能看 pc.Password 是否为空——pgx 的 ParseConfig 会把 PGPASSWORD 之类的
		// 环境缺省值填进去（Windows runner 上就见过 "root"），那不代表 DSN 里写了口令。
		if pw := cfg.Params["password"]; pw != "" {
			pc.Password = pw
		}
	}
	if u := cfg.Params["user"]; u != "" && !dsnHasUser(cfg.DSN) {
		pc.User = u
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

// dsnHasPassword 判断 DSN 自己有没有写口令：URI 形态看 userinfo 里有没有 `:`，
// keyword 形态看 `password=`。
func dsnHasPassword(dsn string) bool {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if u, err := url.Parse(dsn); err == nil && u.User != nil {
			_, ok := u.User.Password()
			return ok
		}
		return false
	}
	for _, f := range strings.Fields(dsn) {
		if strings.HasPrefix(strings.ToLower(f), "password=") {
			return true
		}
	}
	return false
}

// dsnHasUser 判断 DSN 自己有没有写用户名：URI 形态看 userinfo，keyword 形态看 `user=`。
// pgx 会把缺省用户填成 OS 用户名，所以不能拿 pc.User 反推"DSN 里有没有"。
func dsnHasUser(dsn string) bool {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if u, err := url.Parse(dsn); err == nil && u.User != nil && u.User.Username() != "" {
			return true
		}
		return false
	}
	for _, f := range strings.Fields(dsn) {
		if strings.HasPrefix(strings.ToLower(f), "user=") {
			return true
		}
	}
	return false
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
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rows, err := c.c.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, queryErr("query", err)
	}
	defer rows.Close()

	out := map[string]any{"columns": []any{}, "rows": []any{}}
	cols := make([]any, 0, len(rows.FieldDescriptions()))
	for _, fd := range rows.FieldDescriptions() {
		cols = append(cols, string(fd.Name))
	}
	out["columns"] = cols
	out["column_types"] = columnTypes(c.c, rows.FieldDescriptions())
	// 空结果集必须是 [] 而不是 null：信封契约里数组恒为数组（04 §4.2），
	// nil 切片一旦序列化就是 null，Agent 侧 defensive parsing 的地狱。
	// max_rows 是显式翻页参数：给定时读满即停，并如实标注 truncated，
	// 不做静默截断（ADR-061）。0 = 不限，与 psql 一次取完一致。
	maxRows := effectiveMaxRows(params)
	maxBytes := effectiveMaxBytes(params)
	data := []any{}
	used := 0
	truncated := false
	byteCut := false
	for rows.Next() {
		if maxRows > 0 && len(data) >= maxRows {
			truncated = true
			break
		}
		vals, verr := rows.Values()
		if verr != nil {
			return nil, queryErr("scan", verr)
		}
		row := make([]any, len(vals))
		for j, v := range vals {
			row[j] = norm(v)
		}
		rb := types.RowBytes(row)
		if maxBytes > 0 && used+rb > maxBytes {
			byteCut = true
			break
		}
		used += rb
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr("rows", err)
	}
	out["rows"] = data
	out["row_count"] = len(data)
	out["truncated"] = truncated || byteCut
	out["row_limit"] = maxRows
	if byteCut {
		appendWarning(out, types.TruncBytesWarning(maxBytes, len(data), used, "行"))
	}
	if truncated {
		appendWarning(out, types.TruncRowWarning(maxRows, "行"))
	}
	// COPY ... TO STDOUT 的字节流不在 db.query 的信封契约内：pgx 会把它读空，
	// 结果看起来是 columns=[] / rows=[] 的"成功"——这属于静默降级。
	// 按服务不可用如实报出，由调用方改用 SELECT。
	if len(data) == 0 && len(cols) == 0 && strings.HasPrefix(rows.CommandTag().String(), "COPY") {
		return nil, types.E(types.ErrServiceNotAvailable,
			"COPY TO STDOUT 的流式结果无法在单次信封内返回；请改用 SELECT")
	}
	// 多语句的结果集数量（ADR-095）：pgx v5 的 Rows 不实现 NextResultSet，
	// 信封只能承载首个结果集——这是驱动能力边界，不是插件取舍。
	// 所以必须自己说出来：agent 拿到 ok=true 却只有第一组 rows 时，
	// 会把"没返回"误读成"不存在"（例如 `UPDATE …; SELECT count(*) …` 的校验丢失）。
	if n := types.CountStatements(sqlText); n > 1 {
		appendWarning(out, fmt.Sprintf(
			"语句共 %d 条，本次只返回第 1 个结果集（PostgreSQL 驱动只暴露首个结果集）；要拿到后续结果，请把它们拆成独立调用。",
			n))
	}
	return out, nil
}

// defaultMaxRows 是未显式给 max_rows 时的默认行数上限（ADR-087）。
//
// 理由：agent 拿到十万行 JSON 会把上下文撑爆，而"不声不响截断"又是撒谎。
// 所以给一个保守默认上限 + 如实标注 truncated/row_limit；显式 max_rows=0 表示不限。
const defaultMaxRows = 1000

// effectiveMaxBytes：字节上限，缺省 0=不限（与 http/file 的 max_bytes 语义一致）。
func effectiveMaxBytes(params map[string]any) int {
	if _, ok := params["max_bytes"]; ok {
		return intParam(params, "max_bytes")
	}
	return 0
}

// appendWarning 追加一条 warnings（多个原因可共存，不互相覆盖）。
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

// table 是 schema 结果里的一张表（本地结构，ADR-041 下不再用 types.Table）。
type table struct {
	Name    string
	Schema  string
	Kind    string
	Columns []column
}

// column 是表的一列自省信息（本地结构，ADR-041 下不再用 types.Column）。
type column struct {
	Name string
	Type string
}

// schema 返回用户表/视图清单 + 列定义（information_schema.tables JOIN columns）。
//
// 列名与数据类型取自 PG 自身的 information_schema，宿主不解释、不归一化。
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
	c, err := i.get(instanceID)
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
	tables := []table{}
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
			ti = len(tables)
			idx[key] = ti
			tables = append(tables, table{Name: name, Schema: schema, Kind: strings.ToLower(typ)})
		}
		if colName != "" {
			tables[ti].Columns = append(tables[ti].Columns, column{Name: colName, Type: colType})
		}
	}
	// 转成 JSON 友好形态：tables → []any（每表 map + columns 数组）。
	out := make([]any, 0, len(tables))
	for _, t := range tables {
		m := map[string]any{"name": t.Name, "schema": t.Schema, "kind": t.Kind}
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

// write 执行写语句：SQL 原样交给 PG，一次 Exec（simple protocol）。
//
// 不切分、不包事务：多语句与 PL/pgSQL 块由服务端执行，与 psql 一致。
// 需要原子性时由调用方显式 `BEGIN … COMMIT`（服务端支持，宿主不拦）。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	sqlText, _ := params["sql"].(string)
	if sqlText == "" {
		return nil, types.E(types.ErrBadArgument, "sql 必须提供非空语句")
	}
	args, pErr := types.BindArgs(params[types.ParamName])
	if pErr != nil {
		return nil, pErr
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	// 绑定参数时只能走 extended 协议：simple 协议没有参数位，extended 协议只装**一条**
	// 语句。"可绑定"与"多语句"在 PG 协议层是互斥的（ADR-082），这里不替调用方取舍：
	// 真把多语句塞进带参数的调用，由服务端原文报出（"cannot insert multiple commands
	// into a prepared statement"），插件不做预判。
	if len(args) > 0 {
		tag, werr := c.c.Exec(ctx, sqlText, args...)
		if werr != nil {
			return nil, queryErr("write", werr)
		}
		return map[string]any{"affected": int(tag.RowsAffected())}, nil
	}
	// 整串一次交给服务端（不切分、不改写、不包事务）。
	//
	// affected 不能取 conn.Exec 的 tag：它只保留**最后一条**语句的 CommandTag。
	// simple protocol 下服务端对每条语句各回一个 CommandComplete，用 PgConn().Exec
	// 读全部结果并累加，才是整串语句的真实影响行数——无需切分 SQL（ADR-029）。
	mrr := c.c.PgConn().Exec(ctx, sqlText)
	results, err := mrr.ReadAll()
	if err != nil {
		// ADR-105：simple protocol 下"失败前已完成的语句"就是 results 里已经回来的
		// CommandComplete 条数——服务端给的读数，不是猜的。没有就不填。
		//
		// rolled_back 按**PG 自己的事务语义**算（ADR-107）：一条 Query 里的多条语句由
		// 服务端放在**同一个隐式事务**里执行，中途报错则整批回滚——所以 TxStatus='I'
		// 并不等于"行留下了"（ADR-106 用 TxStatus 判，真 PG 16.4 上会谎报
		// rolled_back:false 而库里是 0 行）。唯一让已完成语句落库的服务端信号是
		// 它确实回过 COMMIT（显式事务里 COMMIT 已执行）。事务控制语句本身不计入
		// applied，也不计入 rows。
		if len(results) > 0 {
			statements, rows, committed := summarizeCompleted(results)
			if statements > 0 {
				pe := types.FromError(queryErr("write", err))
				return nil, types.EPartial(pe.Code, pe.Message, map[string]any{
					"applied":     int(rows),
					"unit":        "rows",
					"statements":  statements,
					"rolled_back": !committed,
				})
			}
		}
		return nil, queryErr("write", err)
	}
	var affected int64
	for _, r := range results {
		affected += r.CommandTag.RowsAffected()
	}
	return map[string]any{"affected": int(affected)}, nil
}

// summarizeCompleted 从已回来的 CommandComplete 里读出"写完但可能已回滚"的量
// （ADR-107）：语句数与影响行数只统计**非事务控制**语句；committed 表示服务端
// 是否回过 COMMIT——PG 把一条 Query 的多条语句放在同一隐式事务里，出错即整批
// 回滚，所以只有 COMMIT 能让前面的语句落库。
func summarizeCompleted(results []*pgconn.Result) (statements int, rows int64, committed bool) {
	for _, r := range results {
		tag := strings.ToUpper(strings.TrimSpace(r.CommandTag.String()))
		switch {
		case tag == "BEGIN" || tag == "START TRANSACTION" || tag == "COMMIT" ||
			tag == "ROLLBACK" || strings.HasPrefix(tag, "SAVEPOINT") || strings.HasPrefix(tag, "RELEASE"):
			if tag == "COMMIT" {
				committed = true
			}
			continue
		}
		statements++
		rows += r.CommandTag.RowsAffected()
	}
	return statements, rows, committed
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

// queryErr 只决定 error.code（连接/协议层 → CONNECT_FAILED，其余 → GENERIC），
// message 保留 PG 的原始报错文本，不加前缀、不改写。
// 唯一例外是 DSN 里的口令：sanitize 只把密文替换为 ***，其余字符逐字保留。
//
// 判定只用驱动自带的类型，不猜错误文本（ADR-076）：pgx 的 SafeToRetry 就是它对
// "连接层出错、还没写出去"的官方判断；42501 是服务端给的 insufficient_privilege。
func queryErr(op string, err error) error {
	if err == nil {
		return nil
	}
	msg := sanitize(err.Error())
	// 参数个数与占位符不符（pgx 的 `unused argument` / `insufficient arguments`）是
	// 调用方写错了，不是后端出错（ADR-120）。
	if v := types.BindCountViolation(err); v != nil {
		return v
	}
	// 42501 = insufficient_privilege：身份认证成功，是 GRANT/RLS 不允许（ADR-066）。
	// 28xxx（invalid_password 等）是**认证**失败，仍归 CONNECT_FAILED，不混为一谈。
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "42501" {
			return types.E(types.ErrAuthorizationFailed, msg)
		}
		if strings.HasPrefix(pgErr.Code, "28") {
			return types.E(types.ErrConnectFailed, msg)
		}
	}
	if code := types.CtxCodeOf(err); code != "" {
		// 宿主时钟/信号到了，不是"连不上"：DeadlineExceeded 也满足 net.Error，必须先判
		// （ADR-077）；两种结局的判定只有一份（ADR-079）。
		return types.E(code, msg)
	}
	if pgconn.SafeToRetry(err) {
		return types.E(types.ErrConnectFailed, msg)
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return types.E(types.ErrConnectFailed, msg)
	}
	return types.E(types.ErrGeneric, msg)
}

// norm 把 pgx 扫描值归一化为 JSON 友好类型。
//
// 原则：能无损还原成 JSON 原生的就还原（标量 / 对象 / 数组），二进制一律 {"$b64":"..."}。
// bytea 直接当文本会把 [0x00 0xFF] 静默换成 U+FFFD 或非法 JSON（ADR-084；
// 与 file.open / mq.consume 的 base64 口径一致，只是这里带显式标签，见 types.BinaryValue）。
func norm(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case json.RawMessage:
		return t
	case []byte:
		// pgx 的 []byte 只来自 bytea（文本列给 string），所以这里不需要类型名判断。
		return types.BinaryValue(t)
	case [16]byte:
		// uuid 在 simple protocol 下解成 [16]byte；直接 fmt 会得到 "[17 17 ...]"。
		return uuidText(t)
	case pgtype.UUID:
		return t.String()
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
	case pgtype.Interval:
		// Value() 走 IntervalCodec 文本编码，得到 PG 原生文本（"2 days 03:00:00"），
		// 避免泄漏 {Microseconds Days Months Valid} 结构。
		if s, err := t.Value(); err == nil && s != nil {
			return s
		}
		return nil
	case map[string]any:
		return t // jsonb 已是原生 JSON 对象
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = norm(e)
		}
		return out
	}
	// 其余容器型（pgx 的数组可能解成 []int32 / []string 等具体切片、jsonb 可能是
	// map[string]string）按结构递归；这样 new 值类型不需要改 norm。
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = norm(rv.Index(i).Interface())
		}
		return out
	case reflect.Map:
		m := make(map[string]any, rv.Len())
		for _, k := range rv.MapKeys() {
			m[fmt.Sprint(k.Interface())] = norm(rv.MapIndex(k).Interface())
		}
		return m
	}
	// 兜底：仍保证信封可序列化，但这类值说明类型未覆盖（ADR-037 的退出条件）。
	return fmt.Sprint(v)
}

// uuidText 把 16 字节 uuid 还原成标准文本形式。
func uuidText(b [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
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
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"db.write"},
		// ADR-016：能力入参自述（宿主 loom schema 合成 draft-07 properties）。
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql":   { "type": "string", "description": "SQL 语句（返回 columns+rows 形态，PostgreSQL 方言）" },
					"max_rows": { "type": "integer", "minimum": 0, "default": 1000, "description": "最多返回的行数；缺省 1000，显式 0=不限；达到上限时 truncated=true，不会静默截断（ADR-087）" },
					"max_bytes": { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按行累计，含单元格大小）；缺省 0=不限。大文本/JSON 列会把信封撑到 MB 级，行数上限挡不住，需要它兜底；截断时 truncated=true 且 warnings 说明原因（ADR-097）" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应 SQL 占位符（PostgreSQL 用 $1,$2…）；省略=不绑定。只接受标量 string/number/boolean/null，二进制用 {\"$b64\":\"<base64>\"}（ADR-082/084）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "SQL 语句（返回 affected 形态：DML/DDL/DCL/维护语句均可）" },
					"params": { "type": "string", "contentMediaType": "application/json", "x-loom-json-top": "array", "description": "绑定参数：JSON 数组文本，按顺序对应占位符 $1,$2…；省略=不绑定。只接受标量 string/number/boolean/null。绑定走 extended 协议，而该协议本身只装一条语句——真把多语句塞进来时由服务端原文报错（cannot insert multiple commands into a prepared statement），插件不预判；要一次执行多条语句请省略 params（ADR-082）" }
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
						"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述（行数上限或字节上限），宿主会提升到信封 warnings（ADR-090/116）" }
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
							"schema":  { "type": "string" },
							"kind":    { "type": "string", "description": "table / view 等，由驱动自述" },
							"columns": { "type": "array", "items": {
								"type": "object",
								"properties": {
									"name": { "type": "string" },
									"type": { "type": "string", "description": "驱动自述的列类型（PostgreSQL 是 format_type 文本）" }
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

// intParam 取整数参数（缺省 0 = 不限）。
// columnTypes 取驱动自述的列类型名，与 columns 同序（ADR-083）：值归一化成 JSON 之后，
// "这列本来是 timestamptz / jsonb / bytea 还是 text"只有驱动知道；没给就是空串，不猜。
//
// PG 的类型名来自服务端在 RowDescription 里回的 OID，经 pgx 的 TypeMap 反查——
// 不用 Go 侧反射类型冒充，因为那是"驱动怎么装它"，不是"数据库说它是什么"。
func columnTypes(conn *pgx.Conn, fds []pgconn.FieldDescription) []any {
	tm := conn.TypeMap()
	out := make([]any, 0, len(fds))
	for _, fd := range fds {
		t, ok := tm.TypeForOID(fd.DataTypeOID)
		if !ok {
			out = append(out, "")
			continue
		}
		out = append(out, t.Name)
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
