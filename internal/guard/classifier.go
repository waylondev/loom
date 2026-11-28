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

// writeVerbs 是 SQL 写操作词表（H9：仅这些属于"已声明写"；其余全部拒绝）。
// 注意：这是 guard 侧单一来源之一；策略侧写词表经 WriteOps 同源（ADR-015）。
var writeVerbs = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true,
}

// 读动词族（SELECT 及无副作用的派生；H9）。
var readVerbs = map[string]bool{
	"SELECT": true, "SHOW": true, "DESCRIBE": true, "PRAGMA": true,
	"VALUES": true, "TABLE": true,
}

// 边界动词：永远拒绝（DDL/DCL/事务/过程/复制/服务端执行/会话管理，05 §1.1/H9）。
var boundaryVerbs = map[string]bool{
	// DDL
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true,
	"RENAME": true, "COMMENT": true, "GRANT": true, "REVOKE": true,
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

	// 显式写词表（H9）
	if writeVerbs[upper] {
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
