package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/loom-cli/loom-sdk/types"
)

// Result 是守卫判定结果（08 §2 Guard.Check 签名）。
type Result struct {
	// Class 是整体判定（读写拒绝；多语句取最严格）。
	Class Class

	// Ops 是被批准执行的语句动词清单（审计/策略断言用）。
	Ops []string

	// Statements 是**本次放行的语句序列**（ADR-022）。
	// 宿主据此下发 WriteRequest.Statements，插件按同一序列逐条执行——
	// 保证「守卫判定的语句集 == 插件执行的语句集」，消除两层切分差异。
	Statements []string

	// RejectReason 是拒绝原因（fail-closed 消息）。
	RejectReason string
}

// Check 是宿主守卫入口（08 §2 Guard.Check(ctx, svc, params, sqlParam, dialect)）。
//
// 参数：
//   - svc: 能力名（db.query / db.write / mq.publish / mq.consume / file.open / file.write …）
//   - params: 命令参数映射（含 sql/text/topic/path/max_rows/max_bytes/max_messages 等）
//   - sqlParam: manifest 声明的 guard.sqlParam（H2：SQL 文本所在参数名）
//   - dialect: manifest 声明的 guard.dialect（ADR-013）：generic/postgres/mysql/oracle/redis；
//     缺省 generic（fail-closed）；redis 表示入参是 Redis 命令而非 SQL，走 §1.3 白名单分类器
//
// 行为（fail-closed）：
//   - db 写/查询能力：sqlParam 必须声明且在 params 中为非空字符串，否则拒绝（H2）；
//   - SQL 逐句分类：仅放行读（db.query）或显式写（db.write 且策略已放行）；
//   - Redis 命令分类：仅放行白名单读（db.query）或白名单写（db.write 且策略已放行）；
//   - 资源限额：宿主 clamp 并返回 BAD_ARGUMENT（05 §3.6、03 §5.3）。
func Check(ctx context.Context, svc string, params map[string]any, sqlParam string, dialect Dialect) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	switch svc {
	case "db.query":
		return checkDBSQL(params, sqlParam, false, dialect)
	case "db.write":
		return checkDBSQL(params, sqlParam, true, dialect)
	case "mq.publish":
		return checkMQPublish(params)
	case "mq.consume":
		return checkMQConsume(params)
	case "file.open":
		return checkFileOpen(params)
	case "file.write":
		return checkFileWrite(params)
	case "file.delete":
		return checkFileDelete(params)
	case "file.list":
		return okResult(ClassRead, "file.list"), nil
	case "echo.echo", "echo":
		return okResult(ClassRead, "echo"), nil
	default:
		// 不认识的服务 → fail-closed 拒绝（PLUGIN_UNAVAILABLE 语义在命令层；此处保守）
		return nil, types.E(types.ErrServiceNotAvailable,
			"guard: unknown service "+svc)
	}
}

// okResult 构造通过结果。
func okResult(c Class, op string) *Result {
	return &Result{Class: c, Ops: []string{op}}
}

// ---- db ----

// checkDBSQL 校验 db.query / db.write。
// checkDBSQL 校验 db.query / db.write。
// wantWrite=true 表示 db.write 能力：语句必须全为显式写类别（INSERT/UPDATE/DELETE/MERGE）。
// wantWrite=false 表示 db.query：语句必须全为读类别（SELECT 家族）。
// 任一语句为 Reject → 整体拒绝（fail-closed）。
// dialect（ADR-013）：redis 时按 Redis 命令文法逐行分类（checkRedisCommands），其余按 SQL。
func checkDBSQL(params map[string]any, sqlParam string, wantWrite bool, d Dialect) (*Result, error) {
	// H2：sqlParam 必须声明且参数存在且为非空字符串
	if sqlParam == "" {
		return nil, types.E(types.ErrPolicyInvalid,
			"guard: db capability must declare guard.sql_param (H2 fail-closed)")
	}
	raw, ok := params[sqlParam]
	if !ok {
		return nil, types.E(types.ErrPolicyInvalid,
			"guard: sql param "+sqlParam+" missing from params (H2 fail-closed)")
	}
	text, ok := raw.(string)
	if !ok || text == "" {
		return nil, types.E(types.ErrPolicyInvalid,
			"guard: sql param "+sqlParam+" must be a non-empty string (H2 fail-closed)")
	}

	// ADR-013：redis 方言 = 命令文法（按行分类，05 §1.3）；其余按 SQL splitter + 方言分类器
	if d == DialectRedis {
		return checkRedisCommands(text, wantWrite)
	}
	if d == "" {
		d = DialectGeneric // 缺省 generic（fail-closed，与 ADR-013 一致）
	}

	stmts := SplitSQL(text)
	if len(stmts) == 0 {
		return nil, types.E(types.ErrPolicyInvalid, "guard: empty SQL (H2 fail-closed)")
	}

	res := &Result{Class: ClassRead, Ops: []string{}, Statements: stmts}
	for _, stmt := range stmts {
		cls, verb := classifySQL(stmt, d)
		if cls == ClassReject {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: SQL rejected: %s (statement: %.60s)", verb, stmt))
		}
		if wantWrite && cls != ClassWrite {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: db.write only allows write statements, got %s: %.60s",
					cls.String(), stmt))
		}
		if !wantWrite && cls != ClassRead {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: db.query only allows read statements, got %s: %.60s",
					cls.String(), stmt))
		}
		res.Ops = append(res.Ops, verb)
	}
	// 多语句混合读写统一按写处理（任一写 → 整体写）；动词大小写归一后比对词表
	for _, v := range res.Ops {
		if writeVerbs[strings.ToUpper(v)] {
			res.Class = ClassWrite
			break
		}
	}
	if wantWrite {
		res.Class = ClassWrite
	}
	return res, nil
}

// checkRedisCommands 按 Redis 命令文法分类入参（ADR-013：manifest guard.dialect=redis）。
// Redis 命令以换行分隔（redis-cli/脚本批模式），逐行取首 token 匹配 白名单/拒绝表（05 §1.3）。
func checkRedisCommands(text string, wantWrite bool) (*Result, error) {
	lines := strings.Split(text, "\n")
	res := &Result{Class: ClassRead, Ops: []string{}, Statements: []string{}}
	nonEmpty := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		nonEmpty++
		cls, verb := classifyRedis(ln)
		if cls == ClassReject {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: redis command rejected: %s (command: %.60s)", verb, ln))
		}
		if wantWrite && cls != ClassWrite {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: db.write only allows write commands, got %s: %.60s",
					cls.String(), ln))
		}
		if !wantWrite && cls != ClassRead {
			return nil, types.E(types.ErrReadOnlyViolation,
				fmt.Sprintf("guard: db.query only allows read commands, got %s: %.60s",
					cls.String(), ln))
		}
		res.Ops = append(res.Ops, verb)
		res.Statements = append(res.Statements, ln)
	}
	if nonEmpty == 0 {
		return nil, types.E(types.ErrPolicyInvalid, "guard: empty redis command (H2 fail-closed)")
	}
	if wantWrite {
		res.Class = ClassWrite
	}
	return res, nil
}

// clampRows 宿主限额：db.query 结果行数 ≤10000（05 §3.6）。
func clampRows(params map[string]any) (int64, error) {
	const max = 10000
	if v, ok := params["max_rows"]; ok {
		n, ok := toInt64(v)
		if !ok {
			return 0, types.E(types.ErrBadArgument, "guard: max_rows must be an integer")
		}
		if n <= 0 {
			return 0, types.E(types.ErrBadArgument, "guard: max_rows must be positive")
		}
		if n > max {
			return max, nil // clamp（05 §3.6：宿主 clamp，返回 BAD_ARGUMENT 由命令层决定）
		}
		return n, nil
	}
	return max, nil
}

// ---- mq ----

// checkMQPublish 校验 mq.publish（topic + payload 大小）。
func checkMQPublish(params map[string]any) (*Result, error) {
	topic, ok := params["topic"].(string)
	if !ok || topic == "" {
		return nil, types.E(types.ErrBadArgument, "guard: mq.publish requires non-empty topic")
	}
	// payload 大小限额（05 §3.6：单条 ≤1MB）
	if v, ok := params["message"]; ok {
		if s, sok := v.(string); sok && len(s) > 1<<20 {
			return nil, types.E(types.ErrBadArgument, "guard: mq.publish message exceeds 1MB")
		}
	}
	return &Result{Class: ClassWrite, Ops: []string{"mq.publish:" + topic}}, nil
}

// checkMQConsume 校验 mq.consume（max_messages ≤1000，05 §3.6）。
func checkMQConsume(params map[string]any) (*Result, error) {
	if v, ok := params["max_messages"]; ok {
		n, ok := toInt64(v)
		if !ok {
			return nil, types.E(types.ErrBadArgument, "guard: max_messages must be an integer")
		}
		if n <= 0 {
			return nil, types.E(types.ErrBadArgument, "guard: max_messages must be positive")
		}
		if n > 1000 {
			return nil, types.E(types.ErrBadArgument,
				"guard: max_messages exceeds 1000 (clamped limit)")
		}
	}
	return &Result{Class: ClassRead, Ops: []string{"mq.consume"}}, nil
}

// ---- file ----

// checkFileOpen 校验 file.open（max_bytes ≤1MB 默认、≤16MB 上限；05 §3.6）。
func checkFileOpen(params map[string]any) (*Result, error) {
	if v, ok := params["max_bytes"]; ok {
		n, ok := toInt64(v)
		if !ok {
			return nil, types.E(types.ErrBadArgument, "guard: max_bytes must be an integer")
		}
		if n <= 0 {
			return nil, types.E(types.ErrBadArgument, "guard: max_bytes must be positive")
		}
		if n > 16<<20 {
			return nil, types.E(types.ErrBadArgument,
				"guard: max_bytes exceeds 16MB hard cap (05 §3.6)")
		}
		return &Result{Class: ClassRead, Ops: []string{"file.open"}}, nil
	}
	return &Result{Class: ClassRead, Ops: []string{"file.open", "max_bytes:1MB"}}, nil
}

// checkFileWrite 校验 file.write（path 必须提供；大小 ≤16MB）。
func checkFileWrite(params map[string]any) (*Result, error) {
	path, ok := params["path"].(string)
	if !ok || path == "" {
		return nil, types.E(types.ErrBadArgument, "guard: file.write requires non-empty path")
	}
	if v, ok := params["data"]; ok {
		if b, bok := v.(string); bok && len(b) > 16<<20 {
			return nil, types.E(types.ErrBadArgument, "guard: file.write data exceeds 16MB")
		}
	}
	return &Result{Class: ClassWrite, Ops: []string{"file.write:" + path}}, nil
}

// checkFileDelete 校验 file.delete（path 必须提供）。
func checkFileDelete(params map[string]any) (*Result, error) {
	path, ok := params["path"].(string)
	if !ok || path == "" {
		return nil, types.E(types.ErrBadArgument, "guard: file.delete requires non-empty path")
	}
	return &Result{Class: ClassWrite, Ops: []string{"file.delete:" + path}}, nil
}

// toInt64 把 int/int64/float64 转为 int64。
func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), n == float64(int64(n))
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}
