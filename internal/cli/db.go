package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/guard"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// newDBCmd: `loom db query|write|schema --instance <name> [--sql ...]`。
func newDBCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "db",
		Short: "数据库能力（query/write/schema）",
	}
	q := &cobra.Command{Use: "query", Short: "只读查询", RunE: runDBQuery}
	w := &cobra.Command{Use: "write", Short: "写操作（需策略放行）", RunE: runDBWrite}
	s := &cobra.Command{Use: "schema", Short: "读取库表结构", RunE: runDBSchema}
	q.Flags().String("sql", "", "SQL 语句（只读）")
	w.Flags().String("sql", "", "SQL 语句（写）")
	root.AddCommand(q, w, s)
	return root
}

// findInstance 按 ID 查找实例。
func findInstance(cfg *config.File, id string) *config.Instance {
	for i := range cfg.Instances {
		if cfg.Instances[i].ID == id {
			return &cfg.Instances[i]
		}
	}
	return nil
}

// requireSQLText 是 L2 参数形状校验（ADR-020）：SQL 文本必须非空。
// 不读 manifest，故先于 bind —— 空 --sql 直接 BAD_ARGUMENT，
// 不因插件缺失被掩盖成 PLUGIN_UNAVAILABLE。
func (s *session) requireSQLText(sqlText string) *envelope.Envelope {
	if strings.TrimSpace(sqlText) == "" {
		return s.fail("BAD_ARGUMENT", "--sql 必须提供非空语句")
	}
	return nil
}

// guardSQL 执行宿主守卫（05 §1.1：SQL 取位由 manifest guard.sql_param 声明）。
// L4：依赖 manifest，必须在 bind 之后。
func (s *session) guardSQL(sqlText string) (*guard.Result, *envelope.Envelope) {
	gres, err := guard.Check(s.ctx, s.capability,
		map[string]any{"sql": sqlText}, s.manifest.Guard.SQLParam,
		guard.Dialect(s.manifest.Guard.Dialect))
	if err != nil {
		return nil, s.fail(typesCode(err), err.Error())
	}
	return gres, nil
}

// enforceOps 按 §2.4 逐条校验写维度（H4：任一语句/命令未放行 → 整批拒绝）。
func (s *session) enforceOps(gres *guard.Result) *envelope.Envelope {
	pol, fail := s.loadWritePolicy()
	if fail != nil {
		return fail
	}
	for _, op := range gres.Ops {
		if !pol.CanWriteOp(s.capability, s.instance, op) {
			return s.fail("READONLY_VIOLATION", fmt.Sprintf(
				"write policy denies %s on instance %s (op=%s)", s.capability, s.instance, op))
		}
	}
	return nil
}

// runDBQuery: `loom db query --instance <x> --sql "SELECT ..."`。
func runDBQuery(cmd *cobra.Command, args []string) error {
	sqlText, _ := cmd.Flags().GetString("sql")
	s, fail := newSession(cmd, "db", "db.query", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	// L2 参数形状 → L3 插件绑定 → L4 方言守卫（ADR-020 顺序）
	if fail := s.requireSQLText(sqlText); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if _, fail := s.guardSQL(sqlText); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// query 恒 WriteAllowed=false（N5：连接级只读双保险）
	envelope.Emit(s.run(false, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Query(s.ctx, types.QueryRequest{
			InstanceRequest: s.instReq(), SQL: sqlText,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"columns":   res.Columns,
			"rows":      res.Rows,
			"row_count": res.RowCount,
		}, nil
	}))
	return nil
}

// runDBWrite: `loom db write --instance <x> --sql "INSERT ..."`。
func runDBWrite(cmd *cobra.Command, args []string) error {
	sqlText, _ := cmd.Flags().GetString("sql")
	s, fail := newSession(cmd, "db", "db.write", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	if fail := s.requireSQLText(sqlText); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	gres, fail := s.guardSQL(sqlText)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.enforceOps(gres); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// 走到这里 = 每条语句的 op 均已获策略放行 → WriteAllowed=true（插件无判断权）。
	// ADR-022：把守卫放行的语句序列原样下发，插件按同一序列执行 → affected 可累加、
	// 判定集与执行集严格一致。
	envelope.Emit(s.run(true, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Write(s.ctx, types.WriteRequest{
			InstanceRequest: s.instReq(),
			SQL:             sqlText,
			Statements:      gres.Statements,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"affected": res.Affected}, nil
	}))
	return nil
}

// runDBSchema: `loom db schema --instance <x>`（只读；无 SQL 入参 → 不过守卫）。
func runDBSchema(cmd *cobra.Command, args []string) error {
	s, fail := newSession(cmd, "db", "db.schema", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.run(false, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Schema(s.ctx, types.SchemaRequest{InstanceRequest: s.instReq()})
		if err != nil {
			return nil, err
		}
		tables := []map[string]any{}
		for _, t := range res.Tables {
			tables = append(tables, map[string]any{"name": t.Name})
		}
		return map[string]any{"tables": tables}, nil
	}))
	return nil
}

// ---- 辅助 ----

// instReq 构造公共请求头（ADR-010：instance 路由键 + 宿主 deadline）。
func (s *session) instReq() types.InstanceRequest {
	return types.InstanceRequest{
		InstanceID:       s.instance,
		DeadlineUnixNano: deadline(s.ctx),
	}
}

func mustTimeout(cmd *cobra.Command) (d time.Duration) {
	v, _ := cmd.Flags().GetString("timeout")
	d, err := parseTimeout(v)
	if err != nil || d <= 0 {
		return 30 * time.Second
	}
	return d
}

func hasCap(caps []string, capability string) bool {
	for _, c := range caps {
		if c == capability {
			return true
		}
	}
	return false
}
