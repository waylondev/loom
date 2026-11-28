package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/credentials"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/guard"
	"github.com/loom-cli/loom/internal/policy"
	"github.com/loom-cli/loom/internal/registry"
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

// loadConfigFor 加载配置并查实例（失败 → err；缺实例 → err）。
func loadConfigFor(env env, instance string) (*config.File, *config.Instance, error) {
	cfg, err := config.Load(env.cfgPath)
	if err != nil {
		return nil, nil, err
	}
	inst := findInstance(cfg, instance)
	if inst == nil {
		return nil, nil, fmt.Errorf("instance %q not configured", instance)
	}
	return cfg, inst, nil
}

// dbPrepare 加载配置/定位插件/读 manifest/守卫检查/策略放行，返回共享执行上下文。
type dbExec struct {
	start      time.Time
	cmd        *cobra.Command
	env        env
	instance   string
	capability string
	wantWrite  bool
	cfg        *config.File
	inst       *config.Instance
	bin        string
	driver     string
	sqlParam   string
	dialect    guard.Dialect // ADR-013：manifest guard.dialect（缺省 generic）
	ctx        context.Context
	cancel     context.CancelFunc
	pol        *policy.Policy
	gres       *guard.Result
}

// newDBExec 执行公共准备（不启动插件）。
func newDBExec(cmd *cobra.Command, instance, capability string, wantWrite bool) (*dbExec, *envelope.Envelope) {
	e := &dbExec{
		start:      time.Now(),
		cmd:        cmd,
		env:        loadEnv(cmd),
		instance:   instance,
		capability: capability,
		wantWrite:  wantWrite,
	}
	if instance == "" {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			"--instance 必须指定", envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	var err error
	e.cfg, e.inst, err = loadConfigFor(e.env, instance)
	if err != nil {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			err.Error(), envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	kind, driver, perr := parseRef(e.inst.Plugin)
	if perr != nil || kind != "db" {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"instance "+instance+" 不是 db 插件", envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	e.driver = driver
	bin, ferr := locatePlugin(e.env.pluginDir, "db", driver)
	if ferr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			ferr.Error(), envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.bin = bin

	// 能力声明二分（03 §2.3）：未声明 → SERVICE_NOT_AVAILABLE(4)
	m, merr := registry.ReadManifest(bin, []string{})
	if merr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			"read manifest failed: "+merr.Error(), envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	if !hasCap(m.Capabilities, capability) {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"capability "+capability+" 未由插件 "+e.inst.Plugin+" 声明",
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.sqlParam = m.Guard.SQLParam // H2：db 能力已由 registry.Validate fail-closed 保证非空
	// ADR-013：db 能力文法方言（manifest guard.dialect；缺省 generic，registry.Validate 已保证合法）
	e.dialect = guard.Dialect(m.Guard.Dialect)

	e.ctx, e.cancel = runtime.ContextWithTimeout(context.Background(), mustTimeout(cmd))
	return e, nil
}

// grandWait 守卫检查 + 写策略放行（R3）。
func (e *dbExec) guardAndPolicy(sqlText string) (*envelope.Envelope, *guard.Result) {
	params := map[string]any{"sql": sqlText}
	gres, gerr := guard.Check(e.ctx, e.capability, params, e.sqlParam, e.dialect)
	if gerr != nil {
		code := typesCode(gerr)
		return envelope.Fail(e.capability, code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()), nil
	}
	if e.wantWrite {
		// R3：策略必须放行**每条**语句的操作 → 否则 READONLY_VIOLATION(3)，不进传输层
		// （H3 多语句防绕过：任一语句 op 未放行即整批拒绝，不能只看第一条）
		pol := e.writePolicy()
		for _, op := range gres.Ops {
			if !pol.CanWriteOp(e.instance, op) {
				return envelope.Fail(e.capability, "READONLY_VIOLATION",
					fmt.Sprintf("write policy denies %s on instance %s (op=%s)",
						e.capability, e.instance, op),
					envelope.ExitGuardDenied, time.Since(e.start).Milliseconds()), nil
			}
		}
	}
	return nil, gres
}

// writePolicy 加载写策略（每次调用读一次；R6 热重载由宿主重启时重新加载）。
func (e *dbExec) writePolicy() *policy.Policy {
	p, err := policy.Load(policyPath(e.env.home))
	if err != nil || p == nil {
		// 无策略或解析失败 → 全只读（fail-closed）
		return nil
	}
	return p
}

// spawnPlugin 启动插件并连接（凭据解析失败 → CREDENTIAL_NOT_FOUND）。
func (e *dbExec) spawnPlugin(writeAllowed bool) (*runtime.Client, *envelope.Envelope) {
	credVals, cerr := credentials.ResolveAll(e.inst.Credentials)
	if cerr != nil {
		return nil, envelope.Fail(e.capability, "CREDENTIAL_NOT_FOUND",
			cerr.Error(), envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	// 凭据值进连接配置、绝不进插件环境（T9）；DSN 来自 credentials.dsn 或 config.dsn
	dsn := credVals["dsn"]
	if dsn == "" {
		if v, ok := e.inst.Config["dsn"].(string); ok {
			dsn = v
		}
	}
	cl, serr := runtime.Spawn(e.ctx, runtime.Options{
		Bin:        e.bin,
		PluginName: "db-" + e.driver,
		ExtraEnv:   []string{}, // 白名单：本版本无额外注入（凭据不过插件环境）
	})
	if serr != nil {
		code := typesCode(serr)
		return nil, envelope.Fail(e.capability, code, serr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	// 连接（WriteAllowed=N5：宿主按策略注入；连接失败 → CONNECT_FAILED(5)）
	connCfg := types.ConnConfig{
		DSN:          dsn,
		Params:       map[string]string{},
		WriteAllowed: writeAllowed,
	}
	if cerr := cl.RPC().Connect(e.ctx, e.instance, connCfg); cerr != nil {
		cl.Close()
		code := typesCode(cerr)
		if code == "" || code == "GENERIC" {
			code = "CONNECT_FAILED"
		}
		return nil, envelope.Fail(e.capability, code, cerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	return cl, nil
}

// postStdout 统一 ADR-006 stdout 校验（污染 → PLUGIN_CRASHED）。
func (e *dbExec) postStdout(cl *runtime.Client) *envelope.Envelope {
	if ok, why := cl.StdoutOK(); !ok {
		return envelope.Fail(e.capability, "PLUGIN_CRASHED", why,
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	return nil
}

// instanceName 实现 instanceReqSrc（公共请求头来源）。
func (e *dbExec) instanceName() string { return e.instance }

// ctxFor 实现 instanceReqSrc。
func (e *dbExec) ctxFor() context.Context { return e.ctx }

// instReq 构造公共请求头（ADR-010：宿主 deadline + instance 路由键）。
// 所有能力 RPC 请求必须携带 InstanceID，否则 SDK 无法按 instance 路由。
func (e *dbExec) instReq() types.InstanceRequest {
	return instReq(e)
}

// runDBQuery: `loom db query --instance <x> --sql "SELECT ..."`。
func runDBQuery(cmd *cobra.Command, args []string) error {
	sqlText, _ := cmd.Flags().GetString("sql")
	instance := instanceFlag(cmd)
	e, fail := newDBExec(cmd, instance, "db.query", false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	if fail, _ := e.guardAndPolicy(sqlText); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	cl, fail := e.spawnPlugin(false) // query 恒 WriteAllowed=false
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	res, qerr := cl.RPC().Query(e.ctx, types.QueryRequest{InstanceRequest: e.instReq(), SQL: sqlText})
	if qerr != nil {
		code := typesCode(qerr)
		envelope.Emit(envelope.Fail("db.query", code, qerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("db.query", instance, "db-"+e.driver, map[string]any{
		"columns":   res.Columns,
		"rows":      res.Rows,
		"row_count": res.RowCount,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runDBWrite: `loom db write --instance <x> --sql "INSERT ..."`。
func runDBWrite(cmd *cobra.Command, args []string) error {
	sqlText, _ := cmd.Flags().GetString("sql")
	instance := instanceFlag(cmd)
	e, fail := newDBExec(cmd, instance, "db.write", true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	// guardAndPolicy 已做逐语句守卫分类 + 写策略全量校验（H3 多语句防绕过）；
	// 返回 fail 即拒绝（READONLY_VIOLATION 等），不进传输层
	if fail, _ := e.guardAndPolicy(sqlText); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// N5：宿主计算 WriteAllowed。guardAndPolicy 已按每条语句 op 全量校验放行
	// （H3 多语句防绕过），走到这里即全部 op 已获策略放行 → true；插件无判断权。
	cl, fail := e.spawnPlugin(true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	wres, werr := cl.RPC().Write(e.ctx, types.WriteRequest{InstanceRequest: e.instReq(), SQL: sqlText})
	if werr != nil {
		code := typesCode(werr)
		envelope.Emit(envelope.Fail("db.write", code, werr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("db.write", instance, "db-"+e.driver, map[string]any{
		"affected": wres.Affected,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runDBSchema: `loom db schema --instance <x>`（只读；不经过 SQL 守卫）。
func runDBSchema(cmd *cobra.Command, args []string) error {
	start := time.Now()
	instance := instanceFlag(cmd)
	e, fail := newDBExec(cmd, instance, "db.schema", false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	cl, fail := e.spawnPlugin(false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	sres, serr := cl.RPC().Schema(e.ctx, types.SchemaRequest{InstanceRequest: e.instReq()})
	if serr != nil {
		code := typesCode(serr)
		envelope.Emit(envelope.Fail("db.schema", code, serr.Error(),
			envelope.ExitForError(code), time.Since(start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	tables := []map[string]any{}
	for _, t := range sres.Tables {
		tables = append(tables, map[string]any{"name": t.Name})
	}
	envelope.Emit(envelope.OK("db.schema", instance, "db-"+e.driver, map[string]any{
		"tables": tables,
	}, time.Since(start).Milliseconds()))
	return nil
}

// ---- 辅助 ----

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

func policyPath(home string) string {
	if v := os.Getenv("LOOM_WRITE_POLICY"); v != "" {
		return v
	}
	return home + string(os.PathSeparator) + "write-policy.yaml"
}

func loadPolicy(home string) *policy.Policy {
	p, err := policy.Load(policyPath(home))
	if err != nil {
		return nil
	}
	return p
}

var _ = registry.CapDBQuery
