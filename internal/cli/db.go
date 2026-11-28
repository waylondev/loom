package cli

import (
	"strings"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// newDBCmd: `loom db query|write|schema --instance <name> [--sql ...]`。
//
// query / write 的区别是**结果形态**，不是权限：query 期望结果集（columns+rows），
// write 期望受影响行数（affected）。两者都可执行驱动支持的任何语句——
// 能否写由数据库账号权限决定，loom 不预判。
func newDBCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "db",
		Short: "数据库能力（query/write/schema）",
	}
	q := &cobra.Command{Use: "query", Short: "执行并返回结果集（SELECT 等）", RunE: runDBQuery}
	w := &cobra.Command{Use: "write", Short: "执行并返回受影响行数（DML/DDL 等）", RunE: runDBWrite}
	s := &cobra.Command{Use: "schema", Short: "读取库表结构", RunE: runDBSchema}
	q.Flags().String("sql", "", "SQL 语句")
	w.Flags().String("sql", "", "SQL 语句")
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

// requireSQLText 是参数形状校验：SQL 文本必须非空。
// 先于 bind，故空 --sql 直接 BAD_ARGUMENT，不因插件缺失被掩盖成 PLUGIN_UNAVAILABLE。
func (s *session) requireSQLText(sqlText string) *envelope.Envelope {
	if strings.TrimSpace(sqlText) == "" {
		return s.fail("BAD_ARGUMENT", "--sql 必须提供非空语句")
	}
	return nil
}

// runDBQuery: `loom db query --instance <x> --sql "..."`。
func runDBQuery(cmd *cobra.Command, args []string) error {
	sqlText, _ := cmd.Flags().GetString("sql")
	s, fail := newSession(cmd, "db", "db.query", instanceFlag(cmd))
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
	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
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

// runDBWrite: `loom db write --instance <x> --sql "..."`。
// SQL 原样下发：多语句/复合语句由驱动原生执行，宿主不切分。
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
	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Write(s.ctx, types.WriteRequest{
			InstanceRequest: s.instReq(),
			SQL:             sqlText,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"affected": res.Affected}, nil
	}))
	return nil
}

// runDBSchema: `loom db schema --instance <x>`。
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
	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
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

// instReq 构造公共请求头（instance 路由键 + 宿主 deadline）。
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
