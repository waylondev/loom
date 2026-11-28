package guard

import (
	"sort"
	"strings"
)

// Class 是语句/命令的读写类别（H9 二元判定 + fail-closed）。
type Class int

const (
	ClassReject Class = iota // 边界/危险/未知 → 永远拒绝（fail-closed）
	ClassRead                // 只读
	ClassWrite               // 写（需策略放行 + 连接 WriteAllowed=true）
)

func (c Class) String() string {
	switch c {
	case ClassRead:
		return "read"
	case ClassWrite:
		return "write"
	default:
		return "reject"
	}
}

// dialect 是 SQL/命令文法方言（ADR-013：manifest guard.dialect 自述，宿主按此分派分类器）。
type Dialect string

const (
	DialectGeneric  Dialect = "generic"
	DialectPostgres Dialect = "postgres"
	DialectMySQL    Dialect = "mysql"
	DialectOracle   Dialect = "oracle"
	DialectRedis    Dialect = "redis"
)

// ValidDialect 判断字符串是否为合法方言（registry.Validate 用它做枚举校验，ADR-013）。
func ValidDialect(s string) bool {
	switch Dialect(s) {
	case DialectGeneric, DialectPostgres, DialectMySQL, DialectOracle, DialectRedis:
		return true
	}
	return false
}

// writeVerbs 是 SQL 写操作词表（ADR-023：DML + 可策略放行的 DDL 安全子集首动词）。
// 注意：这是 guard 侧单一来源之一；策略侧写词表经 WriteOps 同源（ADR-015）。
var writeVerbs = map[string]bool{
	// DML（始终属于写上下文）
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true,
	// DDL 安全子集首动词（ADR-023）：具体作用对象在 classifyDDL 中二次校验，
	// 过程/权限/扩展类一律永久拒绝（见 ddlForbiddenObjects）
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "RENAME": true,
}

// ddlSafeObjects 是 DDL 允许作用的对象类型（ADR-023）。
// 只覆盖「只改结构、不引入可执行体」的元数据对象；白名单语义（fail-closed）：
// 首个对象类型词不在本表 → 拒绝（FUNCTION/PROCEDURE/TRIGGER/SCHEMA/DATABASE/USER 等自然被拒）。
var ddlSafeObjects = map[string]bool{
	"TABLE": true, "INDEX": true, "VIEW": true, "SEQUENCE": true,
}

// ddlModifiers 是 DDL 首动词与对象类型之间可出现的修饰词（跳过后再取对象类型）。
var ddlModifiers = map[string]bool{
	"OR": true, "REPLACE": true, "UNIQUE": true, "TEMP": true, "TEMPORARY": true,
	"IF": true, "NOT": true, "EXISTS": true, "MATERIALIZED": true, "RECURSIVE": true,
	"FULLTEXT": true, "SPATIAL": true, "CONCURRENTLY": true, "ONLINE": true,
	"CLUSTERED": true, "NONCLUSTERED": true, "COLUMN": true, "CONSTRAINT": true,
	"UNLOGGED": true, "GLOBAL": true, "LOCAL": true, "VIRTUAL": true,
}

// ddlDangerousPhrases 是即便对象类型安全也**永久拒绝**的 DDL 子句（ADR-023）：
// 它们能在结构变更中改变权限或安全策略（属 DCL 语义）。
// 用短语而非单词匹配，避免 CREATE TABLE t (owner TEXT) 这类列名误伤。
var ddlDangerousPhrases = []string{
	"OWNER TO", "ROW LEVEL SECURITY", "SECURITY DEFINER", "SECURITY INVOKER",
	"FORCE ROW LEVEL SECURITY", "SET SCHEMA",
}

// 读动词族（SELECT 及无副作用的派生；H9）。
var readVerbs = map[string]bool{
	"SELECT": true, "SHOW": true, "DESCRIBE": true, "PRAGMA": true,
	"VALUES": true, "TABLE": true,
}

// 边界动词：永远拒绝（事务/过程/复制/服务端执行/会话管理，05 §1.1）。
// DDL 首动词（CREATE/ALTER/DROP/TRUNCATE/RENAME）不在此表——它们经 writeVerbs +
// classifyDDL 的对象白名单二次校验（ADR-023），仅安全子集可被策略放行。
var boundaryVerbs = map[string]bool{
	// 元数据注释（可藏语义；保守拒绝）
	"COMMENT": true,
	// DCL（权限变更一律拒绝，ADR-023）
	"GRANT": true, "REVOKE": true,
	// 事务/会话控制
	"BEGIN": true, "COMMIT": true, "ROLLBACK": true, "SAVEPOINT": true,
	"RELEASE": true, "SET": true, "RESET": true, "USE": true,
	"START": true, "ABORT": true, "END": true, "PREPARE": true, "DEALLOCATE": true,
	// 服务端过程/执行
	"CALL": true, "DO": true, "EXEC": true, "EXECUTE": true, "DECLARE": true,
	"FUNCTION": true, "PROCEDURE": true, "PACKAGE": true, "ANALYZE": true,
	"VACUUM": true, "REINDEX": true, "CLUSTER": true, "CHECKPOINT": true,
	"NOTIFY": true, "LISTEN": true, "UNLISTEN": true, "LOCK": true, "COPY": true,
	"LOAD": true, "DISCARD": true, "IMPORT": true, "EXPORT": true,
	"REFRESH": true, "SECURITY": true, "POLICY": true,
	// 注意：WITH 不在边界表；单独处理（读 CTE / 写 CTE）。
}

// ddlVerbs 是 DDL 首动词（ADR-023）：命中后须经 classifyDDL 的对象白名单二次校验。
var ddlVerbs = map[string]bool{
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "RENAME": true,
}

// classifyDDL 对 DDL 语句做对象白名单校验（ADR-023）。
//
// 判定：取首动词后的首个「对象类型词」（跳过 ddlModifiers 修饰词），
// 必须命中 ddlSafeObjects（TABLE/INDEX/VIEW/SEQUENCE）；否则拒绝（fail-closed）。
// 再对整句做危险短语检测（OWNER TO / ROW LEVEL SECURITY …，DCL 语义）。
//
// 这样 FUNCTION/PROCEDURE/TRIGGER/SCHEMA/DATABASE/USER/EXTENSION 等自然落到拒绝侧，
// 而 CREATE TABLE t (user TEXT, owner TEXT) 这类列名不会误伤。
func classifyDDL(verb, lit string) (Class, string) {
	upper := strings.ToUpper(lit)
	for _, p := range ddlDangerousPhrases {
		if containsWord(upper, p) {
			return ClassReject, "DDL forbidden clause: " + p
		}
	}
	// TRUNCATE 在 SQL 中只能作用于表，语法上可省略 TABLE（MySQL）
	if verb == "TRUNCATE" {
		return ClassWrite, verb
	}
	toks := headTokens(upper, 10)
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if ddlModifiers[t] {
			continue
		}
		if ddlSafeObjects[t] {
			return ClassWrite, verb
		}
		return ClassReject, "DDL object not allowed: " + t + " (" + verb + ")"
	}
	return ClassReject, "DDL without object (" + verb + ")"
}

// headTokens 取语句头部至多 n 个词（按空白与括号切分），用于 DDL 对象定位。
func headTokens(s string, n int) []string {
	out := make([]string, 0, n)
	i, lenS := 0, len(s)
	for i < lenS && len(out) < n {
		for i < lenS && (isSpaceByte(s[i]) || s[i] == '(' || s[i] == ';' || s[i] == ',') {
			i++
		}
		start := i
		for i < lenS && !isSpaceByte(s[i]) && s[i] != '(' && s[i] != ';' && s[i] != ',' {
			i++
		}
		if start < i {
			out = append(out, s[start:i])
		}
	}
	return out
}

// classifySQL 分类单条 SQL 语句。
// stmt 为原始语句（可能含字面量）；字面量与注释内容在危险检测时剥离，防误判。
func classifySQL(stmt string, d Dialect) (Class, string) {
	lit := stripQuotedLiterals(stmt)
	verb := firstToken(lit)
	upper := strings.ToUpper(verb)

	// PL/SQL 块首词（BEGIN/DECLARE 已入边界表；此处兜底）
	if strings.HasPrefix(upper, "BEGIN") || strings.HasPrefix(upper, "DECLARE") {
		return ClassReject, "PL/SQL block verb " + upper
	}

	// SELECT 家族：INTO / FOR 锁 → 拒绝（写或锁边界；H9）
	switch upper {
	case "SELECT", "VALUES", "TABLE":
		if containsSelectBoundary(lit) {
			return ClassReject, "SELECT INTO / FOR-lock not allowed"
		}
		return ClassRead, verb

	case "EXPLAIN":
		// EXPLAIN ANALYZE 会真实执行语句（可产生副作用）→ 拒绝（fail-closed）。
		// 判断必须在**整句**上做（upper 只是首 token "EXPLAIN"，永远匹配不到）。
		if containsWord(strings.ToUpper(lit), "ANALYZE") {
			return ClassReject, "EXPLAIN ANALYZE not allowed"
		}
		return ClassRead, verb
	}

	// 显式写词表（ADR-015/023）：DDL 需二次对象校验，DML 直接归写
	if writeVerbs[upper] {
		if ddlVerbs[upper] {
			return classifyDDL(upper, lit)
		}
		return ClassWrite, verb
	}

	// 只读派生
	if readVerbs[upper] {
		return ClassRead, verb
	}

	// 边界动词（拒绝）
	if boundaryVerbs[upper] {
		return ClassReject, "boundary verb " + upper
	}

	// WITH：读 CTE（尾随 SELECT）或写 CTE；含写动词按写处理
	if upper == "WITH" {
		if hasWriteVerb(lit) {
			return ClassWrite, "CTE with write"
		}
		if !containsWord(strings.ToUpper(lit), "SELECT") {
			return ClassReject, "WITH without SELECT"
		}
		return ClassRead, "WITH SELECT"
	}

	// 未知动词 → fail-closed 拒绝（H9）
	return ClassReject, "unknown verb " + upper
}

// firstToken 返回第一个单词（跳过前导空白与括号类字符）。
func firstToken(s string) string {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && (isSpaceByte(s[i]) || s[i] == '(' || s[i] == '[' || s[i] == ';') {
		i++
	}
	start := i
	for i < len(s) && !isSpaceByte(s[i]) && s[i] != '(' && s[i] != ';' {
		i++
	}
	return s[start:i]
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// stripQuotedLiterals 把引号/dollar-quote 内容替换为空格（保留外壳字符位置：
// 'x' → ' '；避免字面量内动词/关键字造成误判）。
func stripQuotedLiterals(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		switch {
		case c == '\'' || c == '"':
			end := skipQuoted(s, i)
			b.WriteByte(c)
			for j := i + 1; j < end-1 && j < n; j++ {
				b.WriteByte(' ')
			}
			if end <= n {
				b.WriteByte(c)
			}
			i = end
		case c == '$' && startsDollarQuote(s, i):
			end := skipDollarQuote(s, i)
			for j := i; j < end && j < n; j++ {
				b.WriteByte(' ')
			}
			i = end
		case c == '-' && i+1 < n && s[i+1] == '-':
			for i < n && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && s[i+1] == '*':
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// containsSelectBoundary 检测 SELECT INTO 或 FOR 锁（在剥离字面量后的文本上）。
func containsSelectBoundary(lit string) bool {
	upper := strings.ToUpper(lit)
	// 边界词必须作**词边界**匹配（independent word），句尾无尾随空格也能命中；
	// "FOR UDPATE" 等变体由词边界 + 前缀语义覆盖（fail-closed 宁可多拒）。
	for _, marker := range []string{"FOR UPDATE", "FOR SHARE", "FOR NO KEY UPDATE", "FOR KEY SHARE"} {
		if containsWord(upper, marker) {
			return true
		}
	}
	// SELECT INTO（MySQL/Oracle/PostgreSQL：写表/变量）
	if containsWord(upper, "INTO") {
		return true
	}
	return false
}

// hasWriteVerb 检测剥离字面量后的语句是否出现写动词。
func hasWriteVerb(s string) bool {
	upper := strings.ToUpper(s)
	for v := range writeVerbs {
		if containsWord(upper, v) {
			return true
		}
	}
	return false
}

// containsWord 判断 s 中是否出现独立单词 w。
func containsWord(s, w string) bool {
	start := 0
	for {
		idx := strings.Index(s[start:], w)
		if idx < 0 {
			return false
		}
		pos := start + idx
		beforeOK := pos == 0 || !isTokenChar(s[pos-1])
		after := pos + len(w)
		afterOK := after >= len(s) || !isTokenChar(s[after])
		if beforeOK && afterOK {
			return true
		}
		start = pos + len(w)
	}
}

func isTokenChar(c byte) bool {
	return isAlnum(c) || c == '_'
}

// ---- Redis 命令白名单（05 §1.3 deny list） ----

// redisDeny 永远拒绝的 Redis 命令：执行/管理/危险副作用（05 §1.3）。
var redisDeny = map[string]bool{
	"FCALL": true, "FCALL_RO": true, "FUNCTION": true, "EVAL": true, "EVALSHA": true,
	"SCRIPT": true, "DEBUG": true, "SHUTDOWN": true, "CONFIG": true, "CLUSTER": true,
	"SLAVEOF": true, "REPLICAOF": true, "FAILOVER": true, "MONITOR": true,
	"MIGRATE": true, "RESTORE": true, "FLUSHALL": true, "FLUSHDB": true,
	"SAVE": true, "BGSAVE": true, "BGREWRITEAOF": true, "SWAPDB": true,
	"ACL": true, "MODULE": true, "COMMAND": true, "MEMORY": true, "LATENCY": true,
	"SLOWLOG": true, "REPLCONF": true, "PSYNC": true, "SYNC": true, "RESET": true,
}

// redisWrite 写命令（需策略放行 + WriteAllowed=true）。
// ADR-015：TTL/PTTL 移入 redisRead（纯读，无副作用）；SORT 整体按写
// （含无 STORE 变体，MVP 不做参数级 STORE 区分；无 STORE 放行细化走后续 ADR）。
var redisWrite = map[string]bool{
	"SET": true, "SETNX": true, "SETEX": true, "PSETEX": true, "GETSET": true,
	"GETDEL": true, "GETEX": true, "SETRANGE": true, "APPEND": true, "INCR": true,
	"INCRBY": true, "INCRBYFLOAT": true, "DECR": true, "DECRBY": true,
	"MSET": true, "MSETNX": true, "DEL": true, "UNLINK": true, "EXPIRE": true,
	"EXPIREAT": true, "PEXPIRE": true, "PEXPIREAT": true, "PERSIST": true,
	"RENAME": true, "RENAMENX": true, "COPY": true,
	"MOVE": true, "SORT": true, "LPUSH": true, "RPUSH": true, "LPOP": true,
	"RPOP": true, "LSET": true, "LREM": true, "LTRIM": true, "RPOPLPUSH": true,
	"LMOVE": true, "BZPOPMIN": true, "BZPOPMAX": true, "LMPOP": true,
	"SADD": true, "SREM": true, "SPOP": true, "SMOVE": true,
	"ZADD": true, "ZREM": true, "ZINCRBY": true, "ZPOPMIN": true, "ZPOPMAX": true,
	"HSET": true, "HSETNX": true, "HMSET": true,
	"HDEL": true, "HINCRBY": true, "PFADD": true, "PFMERGE": true, "XADD": true,
	"XDEL": true, "XTRIM": true, "XSETID": true, "XGROUP": true, "XCLAIM": true,
	"XAUTOCLAIM": true, "BITOP": true, "BITFIELD": true, "GEOADD": true, "GEOREM": true,
	"PUBLISH": true,
}

// redisRead 明确只读命令。
// ADR-015：TTL/PTTL 在读表（纯读，无副作用）；不再同时出现在写表。
var redisRead = map[string]bool{
	"GET": true, "MGET": true, "STRLEN": true, "EXISTS": true, "TYPE": true,
	"TTL": true, "PTTL": true, "KEYS": true, "SCAN": true, "RANDOMKEY": true,
	"OBJECT": true, "DUMP": true,
	"LRANGE": true, "LLEN": true, "LINDEX": true, "LPOS": true, "SMEMBERS": true,
	"SCARD": true, "SISMEMBER": true, "SMISMEMBER": true, "SRANDMEMBER": true,
	"SINTER": true, "SUNION": true, "SDIFF": true, "ZRANGE": true, "ZRANGEBYSCORE": true,
	"ZRANGEBYLEX": true, "ZREVRANGE": true, "ZCARD": true, "ZSCORE": true,
	"ZMSCORE": true, "ZCOUNT": true, "HGET": true, "HMGET": true, "HGETALL": true,
	"HKEYS": true, "HVALS": true, "HLEN": true, "HEXISTS": true, "HSTRLEN": true,
	"PFCOUNT": true, "XRANGE": true, "XREVRANGE": true, "XLEN": true, "XREAD": true,
	"XINFO": true, "XPENDING": true, "XACK": true, "XREADGROUP": true, "TIME": true,
	"PING": true, "ECHO": true, "DBSIZE": true, "INFO": true, "CLIENT": true,
	"SUBSCRIBE": true, "UNSUBSCRIBE": true, "PSUBSCRIBE": true, "PUNSUBSCRIBE": true,
	"PUBSUB": true, "SELECT": true, "TOUCH": true, "EXPIRETIME": true, "PEXPIRETIME": true,
	"LOLWUT": true,
}

// WriteOps 返回守卫认可的全部写动词（ADR-015：写策略词表的**单一来源**）。
// = SQL 写词表（writeVerbs：INSERT/UPDATE/DELETE/MERGE）∪ Redis 写命令表（redisWrite，
// 含 SET/DEL/EXPIRE/INCR/LPUSH/HSET/ZADD/SADD/XADD 等）。internal/policy 的
// validateOp 依此校验策略 operations 词表（不再自持枚举），新方言写动词扩展分类器
// 即自动进入策略词表（"一切皆插件"闭合到写策略层）。返回排序后的视图（稳定）。
func WriteOps() []string {
	seen := make(map[string]bool, len(writeVerbs)+len(redisWrite))
	for v := range writeVerbs {
		seen[v] = true
	}
	for v := range redisWrite {
		seen[v] = true
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// classifyRedis 分类 Redis 命令（按行处理批命令）。
func classifyRedis(cmdline string) (Class, string) {
	verb := firstToken(cmdline)
	upper := strings.ToUpper(verb)

	if redisDeny[upper] {
		return ClassReject, "redis deny command " + upper
	}
	if redisWrite[upper] {
		return ClassWrite, upper
	}
	if redisRead[upper] {
		return ClassRead, upper
	}
	return ClassReject, "unknown redis command " + upper
}
