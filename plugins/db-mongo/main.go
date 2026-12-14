// Command loom-plugin-db-mongo 是 MongoDB 数据库插件（文档库，不是 SQL 库）。
//
// 能力：db.query / db.write / db.schema / db.aggregate。
//
// 与 SQL 驱动的分工一致：**插件只做映射**——参数怎么变成驱动调用、结果怎么变成 JSON、
// 错误怎么归到类别；不切分、不改写、不预判"这条查询该不该跑"。能不能写由 MongoDB 的
// 角色（read / readWrite / custom role）决定，插件与宿主都不做二次授权（AGENTS §1.1）。
//
// Mongo 没有 SQL，所以 db.query 的入参是 collection + filter（ExtJSON 文本），出参是
// documents 而不是 columns+rows。理由记在 docs/02 ADR-081：能力名是稳定的**语义位**
// （"读一批记录"），具体查询语言属于驱动；把 filter 硬塞进 --sql 才是撒谎。
//
// db.aggregate 是 Mongo 的"原样下发"：pipeline 逐段交给服务端，插件不解释阶段名。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

const (
	kind       = "db"
	driver     = "mongo"
	version    = "0.1.11"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）

	// 拓扑发现（server selection）的上限。驱动默认 30s，比 agent 的默认 --timeout
	// 还长——端口不通时那会把"连不上"拖成宿主的 6。取 10s，允许 instance.config 覆盖。
	defaultServerSelection = 10 * time.Second
	defaultConnectTimeout  = 10 * time.Second
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"` // ADR-041
	// ADR-043：写路径由插件自述（审计分类），宿主不猜能力名后缀。
	WriteCapabilities []string `json:"write_capabilities,omitempty"`
}

// conn 是单 instance 的客户端句柄；连接池由驱动自己管，插件不叠第二层（ADR-010）。
type conn struct {
	c  *mongo.Client
	db string // instance.config.database：能力入参没给 database 时的默认库
}

type impl struct {
	mu    sync.Mutex
	conns map[string]*conn
}

// Connect 建立 per-instance 客户端并 ping 一次（幂等：重复 Connect 先关旧客户端）。
//
// 为什么 Connect 就 ping：mongod 的认证失败发生在第一条命令上。不 ping 的话
// "口令错"会拖到第一次查询才暴露，那时 agent 已经以为是自己的查询写错了。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	c, dbName, err := buildClient(cfg)
	if err != nil {
		return err
	}
	// 不在这里 Ping（ADR-119）：Connect 只做"本地准备"（解析 DSN、建客户端句柄），
	// 探测后端属于调用本身。理由是可判性——Ping 先跑，任何"少了参数"的错误都会
	// 被"连不上/超时"抢先，agent 会去调大 --timeout 而不是补参数。驱动是懒连接的，
	// 真正的不可达仍会在操作时以 CONNECT_FAILED 报出，不会变成静默成功。
	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conns[instanceID]; ok {
		_ = old.c.Disconnect(context.Background())
	}
	i.conns[instanceID] = &conn{c: c, db: dbName}
	return nil
}

// buildClient 组装客户端（独立成函数以便单测断言超时与库名的取值规则）。
func buildClient(cfg types.ConnConfig) (*mongo.Client, string, error) {
	if cfg.DSN == "" {
		return nil, "", types.E(types.ErrBadArgument, "dsn 必须提供（instance config dsn 或 credentials.dsn）")
	}
	// URI 先过驱动自己的解析器：拼错 scheme、端口写成字母，都属于调用方写错了，
	// 归 BAD_ARGUMENT。不先判的话，这类错误会从 mongo.Connect 里以"连不上"的形式冒出来
	// （ADR-076 的同一原则：类别由原因定，不由失败的阶段定）。
	// 顺便取 URI 里的库名：`mongodb://host/loom_ci` 的 /loom_ci 就是默认库，
	// 与其它驱动的 DSN 语义一致（驱动自己不会把它套到 Collection 上）。
	cs, err := connstring.ParseAndValidate(cfg.DSN)
	if err != nil {
		return nil, "", types.E(types.ErrBadArgument, sanitize(err.Error()))
	}
	dbName := cs.Database
	if v := cfg.Params["database"]; v != "" {
		dbName = v // instance.config.database 显式给出时优先
	}
	op := options.Client().ApplyURI(cfg.DSN)
	// 拓扑发现与建连的时限：不让驱动的默认 30s 盖过 agent 的 --timeout。
	ss := defaultServerSelection
	if cfg.Timeout > 0 && cfg.Timeout < ss {
		ss = cfg.Timeout
	}
	if v := cfg.Params["server_selection_timeout"]; v != "" {
		if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
			ss = d
		}
	}
	op = op.SetServerSelectionTimeout(ss).SetConnectTimeout(defaultConnectTimeout)
	if v := cfg.Params["app_name"]; v != "" {
		op = op.SetAppName(v)
	}
	c, err := mongo.Connect(op)
	if err != nil {
		// 走到这里主要是 TLS/拓扑配置层面的失败；URI 形状错在上面已经拦成 BAD_ARGUMENT。
		var iae mongo.InvalidArgumentError
		if errors.As(err, &iae) {
			return nil, "", types.E(types.ErrBadArgument, sanitize(err.Error()))
		}
		return nil, "", connectErr(err)
	}
	return c, dbName, nil
}

// get 取 instance 客户端（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return c, nil
}

// collection 解析出要操作的集合（库名：入参优先，其次 instance.config）。
func (i *impl) collection(instanceID string, params map[string]any) (*mongo.Collection, error) {
	name, err := stringParam(params, "collection")
	if err != nil {
		return nil, err
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	dbName, _ := params["database"].(string)
	if dbName == "" {
		dbName = c.db
	}
	if dbName == "" {
		return nil, types.E(types.ErrBadArgument, "database 必须提供（instance config database 或 --database）")
	}
	return c.c.Database(dbName).Collection(name), nil
}

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "db.query":
		return i.query(ctx, instanceID, params)
	case "db.aggregate":
		return i.aggregate(ctx, instanceID, params)
	case "db.write":
		return i.write(ctx, instanceID, params)
	case "db.schema":
		return i.schema(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// query 等价于 coll.find(filter).project(projection).sort(sort).limit(n)。
//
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

// max_rows 用 limit(max_rows+1) 实现"读满即停 + 如实标注 truncated"：多取一条只为
// 知道"后面还有"，那一条不返回（与 ADR-061 同一口径，不静默截断）。
func (i *impl) query(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	filter, err := docParam(params, "filter")
	if err != nil {
		return nil, err
	}
	coll, err := i.collection(instanceID, params)
	if err != nil {
		return nil, err
	}
	projection, err := docParam(params, "projection")
	if err != nil {
		return nil, err
	}
	sortDoc, err := docParam(params, "sort")
	if err != nil {
		return nil, err
	}
	// 缺省 filter 归一成空文档：mongo-driver v2 的 Find 收到 nil 会直接报
	// "document is nil"（实测 2026-12-10），而"列出整个集合"是最常见的一次调用。
	if filter == nil {
		filter = bson.D{}
	}
	maxRows := effectiveMaxRows(params)
	op := options.Find()
	if projection != nil {
		op.SetProjection(projection)
	}
	if sortDoc != nil {
		op.SetSort(sortDoc)
	}
	if maxRows > 0 {
		op.SetLimit(int64(maxRows) + 1)
	}
	cur, err := coll.Find(ctx, filter, op)
	if err != nil {
		return nil, queryErr("find", err)
	}
	return drain(ctx, cur, maxRows, effectiveMaxBytes(params))
}

// aggregate 把 pipeline 逐段原样交给服务端（插件不解释阶段名、不改写）。
func (i *impl) aggregate(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	pipe, err := docsParam(params, "pipeline", true, true)
	if err != nil {
		return nil, err
	}
	coll, err := i.collection(instanceID, params)
	if err != nil {
		return nil, err
	}
	maxRows := intParam(params, "max_rows")
	cur, err := coll.Aggregate(ctx, pipe)
	if err != nil {
		return nil, queryErr("aggregate", err)
	}
	return drain(ctx, cur, maxRows, effectiveMaxBytes(params))
}

// drain 把游标读成信封形状：documents/document_count/truncated。
//
// documents 恒为数组（空结果集是 []，不是 null）——数组恒为数组（04 §4.2）。
func drain(ctx context.Context, cur *mongo.Cursor, maxRows, maxBytes int) (map[string]any, error) {
	defer cur.Close(ctx)
	docs := []any{}
	truncated := false
	used := 0
	byteCut := false
	for cur.Next(ctx) {
		if maxRows > 0 && len(docs) >= maxRows {
			truncated = true
			break
		}
		// 解成 bson.D 而不是 bson.M：Mongo 的文档是有序的，先落进 Go map 再进 JSON 会被
		// encoding/json 按键名重排，字段顺序就丢了（ADR-099：不替用户重写形状）。
		var m bson.D
		if err := cur.Decode(&m); err != nil {
			return nil, queryErr("decode", err)
		}
		d := norm(m)
		db := types.ValueBytes(d)
		if maxBytes > 0 && used+db > maxBytes {
			byteCut = true
			break
		}
		used += db
		docs = append(docs, d)
	}
	if err := cur.Err(); err != nil {
		return nil, queryErr("cursor", err)
	}
	out := map[string]any{
		"documents":      docs,
		"document_count": len(docs),
		"truncated":      truncated || byteCut,
		"row_limit":      maxRows,
	}
	warns := []string{}
	if byteCut {
		warns = append(warns, types.TruncBytesWarning(maxBytes, len(docs), used, "文档"))
	}
	if truncated {
		warns = append(warns, types.TruncRowWarning(maxRows, "文档"))
	}
	if len(warns) > 0 {
		out["warnings"] = warns
	}
	return out, nil
}

// effectiveMaxBytes：结果字节上限，缺省 0=不限（ADR-097）。
func effectiveMaxBytes(params map[string]any) int {
	if _, ok := params["max_bytes"]; ok {
		return intParam(params, "max_bytes")
	}
	return 0
}

// write 按 op 分发到驱动的写原语；affected 取驱动回报的真实计数。
//
// update 的 affected 用 MatchedCount（"命中的文档数"），与 SQL 的 RowsAffected 同义；
// ModifiedCount 是"值真的变了"的数量，两者在"写回同样的值"时会不同。想在信封里区分
// 这两件事，就得让 affected 有两种含义——那不如只给一个诚实、可对账的 MatchedCount。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	op, err := stringParam(params, "op")
	if err != nil {
		return nil, err
	}
	switch op {
	case "insert":
		return i.insert(ctx, instanceID, params)
	case "update":
		return i.update(ctx, instanceID, params)
	case "delete":
		return i.delete(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrBadArgument, "op 必须是 insert / update / delete，收到 "+op)
	}
}

// insert 写一批文档；affected = 服务端确认写入的文档数。
func (i *impl) insert(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	docs, err := docsParam(params, "documents", true, false)
	if err != nil {
		return nil, err
	}
	coll, err := i.collection(instanceID, params)
	if err != nil {
		return nil, err
	}
	res, err := coll.InsertMany(ctx, docs)
	if err != nil {
		return nil, queryErr("insert", err)
	}
	return map[string]any{"affected": len(res.InsertedIDs)}, nil
}

// update 需要 filter 与 update 文档。filter 缺省被拒不是策略：没有匹配条件的
// "更新"这个请求本身缺参数——要动整个集合就显式写 `{}`，让意图落在参数里。
func (i *impl) update(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	filter, err := docParam(params, "filter")
	if err != nil {
		return nil, err
	}
	if filter == nil {
		return nil, types.E(types.ErrBadArgument, "update 必须提供 filter（作用于全部文档请显式写 {}）")
	}
	update, err := docParam(params, "update")
	if err != nil {
		return nil, err
	}
	if update == nil {
		return nil, types.E(types.ErrBadArgument, "update 必须提供 update 文档（如 {\"$set\":{\"a\":1}}）")
	}
	coll, err := i.collection(instanceID, params)
	if err != nil {
		return nil, err
	}
	if boolParam(params, "many") {
		res, err := coll.UpdateMany(ctx, filter, update)
		if err != nil {
			return nil, queryErr("update", err)
		}
		return map[string]any{"affected": int(res.MatchedCount)}, nil
	}
	res, err := coll.UpdateOne(ctx, filter, update)
	if err != nil {
		return nil, queryErr("update", err)
	}
	return map[string]any{"affected": int(res.MatchedCount)}, nil
}

// delete 需要 filter，理由同 update；affected = 删除的文档数。
func (i *impl) delete(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	filter, err := docParam(params, "filter")
	if err != nil {
		return nil, err
	}
	if filter == nil {
		return nil, types.E(types.ErrBadArgument, "delete 必须提供 filter（清空集合请显式写 {}）")
	}
	coll, err := i.collection(instanceID, params)
	if err != nil {
		return nil, err
	}
	if boolParam(params, "many") {
		res, err := coll.DeleteMany(ctx, filter)
		if err != nil {
			return nil, queryErr("delete", err)
		}
		return map[string]any{"affected": int(res.DeletedCount)}, nil
	}
	res, err := coll.DeleteOne(ctx, filter)
	if err != nil {
		return nil, queryErr("delete", err)
	}
	return map[string]any{"affected": int(res.DeletedCount)}, nil
}

// schema 返回集合清单与各自的索引（文档库没有列，索引就是它的结构自述）。
//
// 集合按名字排序：信封要可对账，驱动的返回顺序不是契约。
func (i *impl) schema(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	dbName, _ := params["database"].(string)
	if dbName == "" {
		dbName = c.db
	}
	if dbName == "" {
		return nil, types.E(types.ErrBadArgument, "database 必须提供（instance config database 或 --database）")
	}
	db := c.c.Database(dbName)
	names, err := db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return nil, queryErr("listCollections", err)
	}
	sort.Strings(names)
	out := make([]any, 0, len(names))
	for _, name := range names {
		idxCur, ierr := db.Collection(name).Indexes().List(ctx)
		if ierr != nil {
			return nil, queryErr("listIndexes", ierr)
		}
		idxs := []any{}
		for idxCur.Next(ctx) {
			var m bson.M
			if derr := idxCur.Decode(&m); derr != nil {
				return nil, queryErr("listIndexes decode", derr)
			}
			unique, _ := m["unique"].(bool)
			entry := map[string]any{"name": fmt.Sprint(m["name"]), "unique": unique}
			if k, ok := m["key"]; ok {
				entry["keys"] = norm(k)
			} else {
				entry["keys"] = map[string]any{}
			}
			idxs = append(idxs, entry)
		}
		if ierr := idxCur.Err(); ierr != nil {
			return nil, queryErr("listIndexes cursor", ierr)
		}
		_ = idxCur.Close(ctx)
		out = append(out, map[string]any{"name": name, "indexes": idxs})
	}
	return map[string]any{"collections": out}, nil
}

// Close 关闭 per-instance 客户端。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if c, ok := i.conns[instanceID]; ok {
		_ = c.c.Disconnect(ctx)
		delete(i.conns, instanceID)
	}
	return nil
}

// ---- 参数解析：三处能力共用，形状统一 ----

// stringParam 取必填的非空字符串参数。
func stringParam(params map[string]any, key string) (string, error) {
	s, _ := params[key].(string)
	if strings.TrimSpace(s) == "" {
		return "", types.E(types.ErrBadArgument, key+" 必须提供非空值")
	}
	return s, nil
}

// docParam 取"必须是 JSON 对象"的可选参数（filter / projection / sort）。
// 缺省/空串 → nil，表示"不限"。
//
// 顶层类型在这里也要判（ADR-120）：宿主已按 schema 的 type=object 拦首字符，
// 但插件是独立可调用的边界，`null`、`[]`、`"5"` 这些"看似有值"的输入一旦放过去，
// filter 变"无条件"就是**读全表**、sort 变数组就是**排序静默失效**，后果比报错重得多。
func docParam(params map[string]any, key string) (any, error) {
	v, ok := params[key]
	if !ok || v == nil {
		return nil, nil
	}
	var raw any = v
	if s, isStr := v.(string); isStr {
		// 显式空串不是"没给"（ADR-122）：读路径上它等于"无条件"（全表），写路径上却被
		// 别处拒掉——同一种"给了个空的"两副处置。无条件请显式写 {}。
		if strings.TrimSpace(s) == "" {
			return nil, types.E(types.ErrBadArgument,
				"--"+key+": 不能为空；无条件请显式写 {}")
		}
		raw = s
	}
	d, err := toBSON(raw)
	if err != nil {
		return nil, err
	}
	switch d.(type) {
	case bson.M, bson.D:
		return d, nil
	}
	return nil, types.E(types.ErrBadArgument,
		"--"+key+" 必须是 JSON 对象（如 {\"a\":1}）；无条件请显式写 {}")
}

// docsParam 取文档数组参数（pipeline / documents）。
//
// 宿主对 array 入参的做法是把每个元素原样传下来（`--documents '{"a":1}'` 可重复，
// 元素是 JSON 文本）。这里逐元素还原成 BSON 文档，并保证结果是文档而不是标量。
// docsParam 取文档数组参数（pipeline / documents）。
//
// required 管"没给"；allowEmpty 管"给了但是空数组"。两者分开是因为空数组的语义
// 属于驱动：`insert --documents '[]'` 没有可写的文档，而 aggregate 的空管道
// 在 MongoDB 里就是"全表"（等价于不加阶段），服务端接收。宿主只负责把
// `'[]'` 原样展开成零个元素，判不判由这里判（ADR-118）。
func docsParam(params map[string]any, key string, required, allowEmpty bool) ([]any, error) {
	raw, ok := params[key]
	if !ok || raw == nil {
		if required {
			// 允许空数组的键（pipeline）不能说"必须非空"——空管道本就是合法取值
			// （全表），得告诉调用方"要么给阶段，要么显式写 []"。
			if allowEmpty {
				return nil, types.E(types.ErrBadArgument,
					"--"+key+" 必须提供（空管道表示全表，要全表请显式写 []）")
			}
			return nil, types.E(types.ErrBadArgument, "--"+key+" 必须提供非空数组")
		}
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, types.E(types.ErrBadArgument, "--"+key+" 必须是数组（每个元素是一段 JSON 对象文本）")
	}
	if len(items) == 0 && required && !allowEmpty {
		return nil, types.E(types.ErrBadArgument, "--"+key+" 必须提供非空数组")
	}
	out := make([]any, 0, len(items))
	for i, it := range items {
		d, err := toBSON(it)
		if err != nil {
			return nil, err
		}
		if _, isDoc := d.(bson.D); !isDoc {
			return nil, types.E(types.ErrBadArgument,
				fmt.Sprintf("%s[%d] 不是 JSON 对象（文档/管道阶段必须是对象）", key, i))
		}
		out = append(out, d)
	}
	return out, nil
}

// intParam 取整数参数（缺省 0）。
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

// boolParam 取布尔参数（缺省 false）。
func boolParam(params map[string]any, key string) bool {
	b, _ := params[key].(bool)
	return b
}

// toBSON 把入参还原成 BSON 值。
//
// 走一遍 JSON 文本再交给驱动的 ExtJSON 解析器（bson.UnmarshalExtJSON），而不是自己
// 逐类型转换：数字类型（int32/int64/double）的判定规则属于驱动——用户写 `1` 就该落
// 整型，写 `1.5` 就该落 double。自己 map[string]any 转换只能拿到 float64，那会把
// 每个整数都存成 double，静默改掉用户的类型。
func toBSON(v any) (any, error) {
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) == "" {
			return nil, types.E(types.ErrBadArgument, "期望 JSON 对象文本，收到空串")
		}
		var out any
		if err := bson.UnmarshalExtJSON([]byte(s), false, &out); err != nil {
			return nil, types.E(types.ErrBadArgument, "不是合法的 JSON 文档/阶段："+err.Error())
		}
		return out, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "无法序列化为 JSON："+err.Error())
	}
	var out any
	if err := bson.UnmarshalExtJSON(b, false, &out); err != nil {
		return nil, types.E(types.ErrBadArgument, "不是合法的 JSON 文档/阶段："+err.Error())
	}
	return out, nil
}

// ---- 结果归一化 ----

// norm 把驱动解出的值变成 JSON 友好类型。
//
// 原则与其它驱动一致（ADR-037）：能无损还原成 JSON 原生的就还原；二进制一律 base64，
// 不猜文本编码（bson.Binary → base64，避免 [0x00 0xFF] 被换成 U+FFFD）。
func norm(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case bson.M:
		return normMap(t)
	case map[string]any:
		return normMap(t)
	case bson.D:
		return normDoc(t)
	case bson.A:
		return normList(t)
	case []any:
		return normList(t)
	case bson.ObjectID:
		return t.Hex()
	case bson.Decimal128:
		return t.String()
	case bson.Binary:
		// 与其他 db 驱动同一口径：二进制一律 {"$b64":"..."}（types.BinaryValue，ADR-084/ADR-099）。
		// 裸 base64 串无法与文本区分，agent 看不出这是字节还是字面量。
		return types.BinaryValue(t.Data)
	case bson.DateTime:
		return t.Time().UTC().Format(time.RFC3339Nano)
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	case bson.Raw:
		var d bson.D
		if err := bson.Unmarshal(t, &d); err != nil {
			return types.BinaryValue(t)
		}
		return normDoc(d)
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return t
	}
	// 兜底：仍保证信封可序列化；走到这里说明驱动给了未覆盖的类型（ADR-037 的退出条件）。
	return fmt.Sprint(v)
}

func normMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = norm(v)
	}
	return out
}

// normDoc 保留文档的字段顺序（bson.D 有序；落到 map 再进 JSON 会被按键名重排）。
// 载体用 types.OrderedObject：它是两端共享的 wire 类型，宿主侧按原序输出（ADR-099）。
func normDoc(d bson.D) types.OrderedObject {
	out := make([]types.Field, len(d))
	for i, e := range d {
		out[i] = types.Field{Key: e.Key, Value: norm(e.Value)}
	}
	return types.OrderedObject{Fields: out}
}

func normList(l []any) []any {
	out := make([]any, len(l))
	for i, e := range l {
		out[i] = norm(e)
	}
	return out
}

// ---- 错误分类：只按驱动类型/错误号判定，message 原文透传（ADR-076） ----

// codeErr 是驱动对"服务端错误码"的统一接口（CommandError / WriteError /
// WriteException / BulkWriteException 都实现它）。
type codeErr interface{ HasErrorCode(int) bool }

// classify 决定错误类别；message 一律保留驱动原文。
func classify(err error, connect bool) types.ErrorCode {
	if err == nil {
		return ""
	}
	// 宿主时钟/信号先判：DeadlineExceeded 也满足 net.Error（ADR-077/079 的同一坑）。
	if code := types.CtxCodeOf(err); code != "" {
		return code
	}
	var ce codeErr
	if errors.As(err, &ce) {
		// 13 = Unauthorized：身份对、角色不允许 → 7。
		if ce.HasErrorCode(13) {
			return types.ErrAuthorizationFailed
		}
		// 18 = AuthenticationFailed：口令/机制不对，是"连不上" → 5。
		if ce.HasErrorCode(18) {
			return types.ErrConnectFailed
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return types.ErrConnectFailed
	}
	if connect {
		// 建连阶段的非网络错误（拓扑发现失败、TLS 握手、URI 解析后的协议错误）
		// 都归"连不上"；真正的参数错在 buildClient 已经拦成 BAD_ARGUMENT。
		return types.ErrConnectFailed
	}
	return types.ErrGeneric
}

// connectErrWithCtx 把"建连失败"归因到正确的一方。
//
// 宿主 ctx 先撤/超时 → 归宿主（CANCELED / TIMEOUT，运行期契约）。
// 宿主还没到死线而 Ping 已经失败 → 这个 deadline 来自插件自己的拓扑选择窗口
// （默认 10s 或 --timeout 更小者），它描述的是"在这个窗口内连不上"，
// 不是"跑得慢"：实测死端口 10.1s 报 TIMEOUT(6)，而同一句话里已经写着
// "connect: connection refused"——类别必须由原因定（ADR-076/079）。
func connectErrWithCtx(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return types.E(types.CtxCodeOf(ctxErr), sanitize(err.Error()))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return types.E(types.ErrConnectFailed, sanitize(err.Error()))
	}
	return connectErr(err)
}

func connectErr(err error) error {
	return types.E(classify(err, true), sanitize(err.Error()))
}

func queryErr(op string, err error) error {
	if err == nil {
		return nil
	}
	_ = op // 操作名不参与分类，也不进 message（原文即文档）
	return types.E(classify(err, false), sanitize(err.Error()))
}

// sanitize 去掉错误消息里的 URI 凭据形状（05 §3.3；SDK 侧还有一层脱敏）。
func sanitize(s string) string {
	scheme := "mongodb://"
	i := strings.Index(s, scheme)
	if i < 0 {
		scheme = "mongodb+srv://"
		i = strings.Index(s, scheme)
	}
	if i < 0 {
		return s
	}
	rest := s[i:]
	at := strings.Index(rest, "@")
	if at < 0 {
		return s
	}
	// scheme 之后、@ 之前先出现 "/"：这个 @ 在 path/query 里，不是凭据。
	if slash := strings.Index(rest[len(scheme):], "/"); slash >= 0 && len(scheme)+slash < at {
		return s
	}
	return s[:i] + scheme + "***@" + rest[at+1:]
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		fmt.Println(string(mustJSON(buildManifest())))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conns: map[string]*conn{}}})
}

// buildManifest 是 manifest 的唯一构造点（validate 子命令与测试共用一份声明）。
func buildManifest() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"db.query", "db.write", "db.schema", "db.aggregate",
		},
		WriteCapabilities: []string{"db.write"},
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["collection"],
				"properties": {
					"collection": { "type": "string", "description": "集合名" },
					"database":   { "type": "string", "description": "库名（缺省取 instance.config.database）" },
					"filter":     { "type": "object", "description": "查询条件（JSON 对象文本；缺省 {} = 全部）" },
					"projection": { "type": "object", "description": "投影（JSON 对象文本，如 {\"a\":1,\"_id\":0}）" },
					"sort":       { "type": "object", "description": "排序（JSON 对象文本，如 {\"n\":-1}）" },
					"max_rows":   { "type": "integer", "minimum": 0, "default": 1000, "description": "最多返回的文档数；缺省 1000，显式 0=不限；达到上限时 truncated=true，不静默截断（ADR-087）" },
					"max_bytes":  { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按文档累计）；缺省 0=不限，截断时 truncated=true 且 warnings 说明原因（ADR-097）" }
				},
				"additionalProperties": false
			}`),
			"db.aggregate": json.RawMessage(`{
				"type": "object",
				"required": ["collection", "pipeline"],
				"properties": {
					"collection": { "type": "string", "description": "集合名（管道第一阶段的输入集合）" },
					"database":   { "type": "string", "description": "库名（缺省取 instance.config.database）" },
					"pipeline":   { "type": "array", "items": { "type": "object" }, "description": "聚合管道：每个元素是一个阶段对象。两种写法等价：逐阶段重复传 --pipeline，或一次传整段 JSON 数组文本（ADR-117）；插件不解释阶段名，原样下发" },
					"max_rows":   { "type": "integer", "minimum": 0, "description": "最多返回的文档数（0=不限）；达到上限时 truncated=true" },
					"max_bytes":  { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按文档累计）；缺省 0=不限，截断时 truncated=true 且 warnings 说明原因（ADR-097）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["collection", "op"],
				"properties": {
					"collection": { "type": "string", "description": "集合名" },
					"database":   { "type": "string", "description": "库名（缺省取 instance.config.database）" },
					"op":         { "type": "string", "enum": ["insert", "update", "delete"], "description": "insert 写 documents；update 用 filter+update；delete 用 filter" },
					"documents":  { "type": "array", "items": { "type": "object" }, "minItems": 1, "description": "insert 的文档数组，至少一个。两种写法等价：逐文档重复传 --documents，或一次传整段 JSON 数组文本（ADR-117）" },
					"filter":     { "type": "object", "description": "update/delete 的匹配条件（必填；作用于全部文档请显式写 {}）" },
					"update":     { "type": "object", "description": "更新文档（如 {\"$set\":{\"a\":1}}），原样下发" },
					"many":       { "type": "boolean", "description": "update/delete 是否作用于全部匹配文档（缺省 false = 只一条）" }
				},
				"additionalProperties": false
			}`),
			"db.schema": json.RawMessage(`{
				"type": "object",
				"properties": {
					"database": { "type": "string", "description": "库名（缺省取 instance.config.database）" }
				},
				"additionalProperties": false
			}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"db.query":     json.RawMessage(docsOut),
			"db.aggregate": json.RawMessage(docsOut),
			"db.write": json.RawMessage(`{
				"type": "object",
				"properties": { "affected": { "type": "integer", "description": "insert: 写入的文档数；update: 命中的文档数；delete: 删除的文档数" } },
				"required": ["affected"]
			}`),
			"db.schema": json.RawMessage(`{
				"type": "object",
				"properties": {
					"collections": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"name":    { "type": "string" },
							"indexes": { "type": "array", "items": {
								"type": "object",
								"properties": {
									"name":   { "type": "string" },
									"keys":   { "type": "object" },
									"unique": { "type": "boolean", "description": "服务端回报的唯一性标记；_id_ 索引不回报该字段（其唯一性由集合保证）" }
								}
							} }
						}
					} }
				},
				"required": ["collections"]
			}`),
		},
	}
}

// docsOut 是 db.query / db.aggregate 共用的出参形状（文档集合）。
const docsOut = `{
	"type": "object",
	"properties": {
		"documents":      { "type": "array", "items": { "type": "object" }, "description": "结果文档（空结果集是 [] 不是 null）" },
		"document_count": { "type": "integer" },
		"truncated":      { "type": "boolean", "description": "max_rows 给定且还有后续文档时为 true" },
		"warnings":       { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述（行数上限或字节上限），宿主会提升到信封 warnings（ADR-090/116）" },
		"row_limit":      { "type": "integer", "description": "本次生效的行数上限（保守默认，0 = 不限）" }
	},
	"required": ["documents", "document_count", "truncated"]
}`

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "manifest marshal:", err)
		os.Exit(1)
	}
	return b
}
