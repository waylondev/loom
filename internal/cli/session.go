package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/audit"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/credentials"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/internal/runtime"
	"github.com/waylondev/loom/sdk/types"
)

// session 是一次能力调用的完整执行上下文。
//
// **这是「标准插件流程」的唯一实现**（一切皆插件 · 宿主零驱动）。
// 流程按"宿主可得信息的确定性"分三层（校验分层：错误优先级单调）：
//
//	L1 实例解析（newSession）：--instance → config.Load → findInstance → parseRef
//	L2 本地校验（调用方在 newSession 之后、bind 之前）：
//	   参数形状（空 SQL/空 topic）、pathroot.Within（file root 边界）
//	   —— 只依赖 config，**不依赖插件是否安装**，故 PATH_VIOLATION/BAD_ARGUMENT
//	   不会被 PLUGIN_UNAVAILABLE 掩盖
//	L3 插件绑定（bind）：registry.Find → registry.ReadManifest → 能力声明二分
//	L4 执行（run）：runtime.Spawn（最小环境 + cookie）→ RPC Connect
//	   → 能力 RPC（Plugin.*）→ stdout 纯净校验 → 单 JSON 信封
//
// 授权不在任何一层：能否写由目标系统自身的账号权限决定（数据库 GRANT、
// SFTP chroot、Kafka ACL）。loom 只做传输、隔离与信封纪律。
//
// db / mq / file / echo 四类命令只提供**命令面**（flag → 请求）与参数形状校验，
// 不各自复制这条流程——新增 kind/驱动只需接线命令到 session。
type session struct {
	start      time.Time
	kind       string // db / mq / file / echo
	capability string // db.query …
	instance   string
	driver     string
	pluginID   string // kind-driver（信封 plugin 字段 / 日志名）
	bin        string
	manifest   *registry.Manifest
	inst       *config.Instance
	cfg        *config.File
	env        env
	timeout    time.Duration
	// extraEnv 是命令面显式声明的白名单环境变量（T9）：仍不继承宿主环境，
	// 只在此追加调用方明确要求透传的键值（如 echo 的 LOOM_ECHO_CHAOS）。
	extraEnv []string
	// needConnect 标记该能力是否需要显式 Connect 前置（db/mq/file 的连接型能力）。
	// 08 §2.1 的流程里 Connect 属于能力族的可选前置，不是协议层固定步骤：
	// echo 无连接语义，命令面置 false（唯一差异点，不再复制整条执行路径）。
	needConnect bool
	ctx         context.Context
	cancel      context.CancelFunc
	// audit 是审计存储（05 §4）：惰性初始化，首次需要时打开 ~/.loom/audit.jsonl。
	// 打开失败 → 保持 nil（审计失败不阻断调用，仅 Healthy 降级可观测）。
	audit *audit.Store
}

// newSession 执行 L1（不拉起进程、不定位插件）：解析实例、装配超时上下文。
//
// 此阶段只读 config，因此调用方可紧接着做 L2 本地参数/路径校验，
// 让参数结论先于插件定位产生（ADR-020）。
func newSession(cmd *cobra.Command, kind, capability, instance string) (*session, *envelope.Envelope) {
	s := &session{
		start:       time.Now(),
		kind:        kind,
		capability:  capability,
		instance:    instance,
		env:         loadEnv(cmd),
		needConnect: true,
	}
	if instance == "" {
		// 「忘了写 --instance」与「这个 kind 根本没有驱动」是两件事（ADR-091）：
		// 前者改调用名就好，后者改调用名永远没用——必须装插件 + 声明实例。
		// 命令面来自内置兜底声明（builtinFallbacks）时最容易被误判成前者。
		if env := s.missingInstance(cmd, kind, capability); env != nil {
			return nil, env
		}
		return nil, envelope.FailFor(capability, "BAD_ARGUMENT",
			"--instance 必须指定（ADR-008：命令以 instance 寻址）", s.ms())
	}

	// 契约参数先于任何 I/O 校验（ADR-074）：--timeout 非法/越界是调用方写错，
	// 不该等读完 config 才说，更不该被静默改成 30s。
	to, terr := mustTimeout(cmd)
	if terr != nil {
		return nil, s.fail("BAD_ARGUMENT", terr.Error())
	}
	s.timeout = to

	var err error
	s.cfg, err = config.Load(s.env.cfgPath)
	if err != nil {
		// 配置文件本身不可用 → CONFIG_INVALID（exit 2），与"命令/参数写错"的
		// BAD_ARGUMENT 分开（09 §7 #13：让 agent 能判"环境坏了"而不是"我传错了"）。
		return nil, s.fail("CONFIG_INVALID", err.Error())
	}
	s.inst = findInstance(s.cfg, instance)
	if s.inst == nil {
		// 03 §3.1：实例不存在 → UNKNOWN_INSTANCE（exit 2）
		//
		// 带上机器可读的实例清单（03 §3.2 修正位）：agent 拼错实例名时最需要的就是
		// "这台机器上到底有哪些"，让它一次改对，而不是再跑一次 status/schema。
		var ids []string
		for i := range s.cfg.Instances {
			ids = append(ids, s.cfg.Instances[i].ID)
		}
		sort.Strings(ids)
		env := s.fail("UNKNOWN_INSTANCE", fmt.Sprintf("instance %q not configured", instance))
		if best, ok := nearestMatch(instance, ids); ok {
			return nil, env.WithHint(
				fmt.Sprintf("实例 %s 未配置；最接近的是 %s。可用实例清单见 expected.instances", instance, best),
				map[string]any{"given": instance, "instance": best, "instances": ids})
		}
		return nil, env.WithHint(
			fmt.Sprintf("实例 %s 未配置；可用实例清单见 expected.instances", instance),
			map[string]any{"given": instance, "instances": ids})
	}

	var k, d string
	if k, d, err = parseRef(s.inst.Plugin); err != nil {
		return nil, s.fail("SERVICE_NOT_AVAILABLE",
			fmt.Sprintf("instance %s: %v", instance, err))
	}
	if k != kind {
		return nil, s.fail("SERVICE_NOT_AVAILABLE",
			fmt.Sprintf("instance %s 是 %s 插件，不是 %s", instance, k, kind))
	}
	s.driver = d
	s.pluginID = kind + "-" + d

	s.timeout = to
	// 只建可取消的**基 ctx**（SIGINT/SIGTERM 取消在途调用）；带 --timeout 的操作
	// 窗口在 runInvoke 里创建——审计落盘不占调用预算（ADR-112）。
	s.ctx, s.cancel = context.WithCancel(rootCtx)
	return s, nil
}

// bind 执行 L3：定位插件二进制、校验完整性（SHA-256）、读取并校验 manifest、校验能力声明。
// 放在 L2 本地参数/路径校验之后 —— 插件安装状态不得掩盖参数结论（ADR-020）。
func (s *session) bind() *envelope.Envelope {
	var err error
	if s.bin, err = registry.Find(s.kind, s.driver, s.env.pluginDir); err != nil {
		return s.fail("PLUGIN_UNAVAILABLE", err.Error())
	}
	// spawn 前完整性校验（06 §3 / 05 §0 T7）：已登记于 index.json 的插件，
	// 二进制 SHA-256 与登记值不符 → 拒绝拉起（防静默篡改）。
	if err := verifyInstalledIntegrity(s.env.home, s.kind, s.driver, s.bin); err != nil {
		return s.fail("PLUGIN_UNAVAILABLE", err.Error())
	}
	if s.manifest, err = registry.ReadManifestCached(s.env.home, s.bin, nil); err != nil {
		return s.fail("PLUGIN_UNAVAILABLE", err.Error())
	}
	// 能力声明二分（05 §2）：未声明 → SERVICE_NOT_AVAILABLE(4)。
	// 两条声明来源都算数：插件 manifest（I10 插件自述）+ 实例级声明（ADR-125，
	// 通常由一份 spec 生成）。后者是"这个实例自称能做什么"，插件是否实现由调用
	// 结果说话（I6），所以这里放行、不预判。
	if !hasCap(s.manifest.Capabilities, s.capability) && !s.declaresCapability() {
		return s.fail("SERVICE_NOT_AVAILABLE",
			"capability "+s.capability+" 未由插件 "+s.inst.Plugin+" 或实例 "+s.instance+" 声明")
	}
	return nil
}

// declaresCapability 判断本实例是否在 config 里声明了当前能力（ADR-125）。
func (s *session) declaresCapability() bool {
	if s.inst == nil || len(s.inst.Capabilities) == 0 {
		return false
	}
	_, ok := s.inst.Capabilities[s.capability]
	return ok
}

// verifyInstalledIntegrity 校验已登记插件的二进制完整性（06 §3）。
//
// 只在 index.json 有该插件登记时校验；未登记（手工放置的插件）不校验，
// 保持与"loom plugin install 负责维护 index"的分工一致——install 是完整性
// 的建立点，宿主只消费登记结果。
func verifyInstalledIntegrity(home, kind, driver, bin string) error {
	idx, err := registry.LoadIndex(filepath.Join(home, "index.json"))
	if err != nil {
		// index.json 损坏/不可读：不阻断（完整性是加固，不是可用性前提），
		// 与"未登记不校验"同理——登记缺失不应让已放置的插件无法使用。
		return nil
	}
	e, ok := idx.Plugins[kind+":"+driver]
	if !ok {
		return nil
	}
	return registry.VerifySHA256(bin, e.SHA256)
}

// ms 返回耗时（信封 metrics）。
func (s *session) ms() int64 { return time.Since(s.start).Milliseconds() }

// fail 构造本会话的失败信封（带 instance/plugin 定位，03 §2.3 只对豁免命令留空）。
func (s *session) fail(code, msg string) *envelope.Envelope {
	return envelope.FailOn(s.capability, s.instance, s.pluginID, code, msg, s.ms())
}

// missingInstance 在 `--instance` 缺失时把两种根因分开（ADR-091）。
//
//   - 该 kind 已配置实例 → BAD_ARGUMENT + expected.instances（拼错名字一眼可改）
//   - 该 kind 一个实例都没有、命令面只来自内置兜底声明 → PLUGIN_UNAVAILABLE(4)：
//     此时"补 --instance"永远补不出来，正确动作是装这个 kind 的插件、并在
//     config.yaml 里声明实例。file.* 在没装 file 插件时正是这种状态（默认
//     file:builtin 兜底只提供命令面与 schema，不提供驱动）。
//
// 返回 nil 表示"没有更具体的说法"，由调用方回落到通用 BAD_ARGUMENT（含配置
// 不可读的情况——那是 CONFIG_INVALID 的地盘，不该在这里冒充参数错误）。
func (s *session) missingInstance(cmd *cobra.Command, kind, capability string) *envelope.Envelope {
	cfg, err := config.Load(s.env.cfgPath)
	if err != nil {
		return nil
	}
	ids := instancesOfKind(cfg, kind)
	if len(ids) == 0 {
		if _, ok := builtinFallbacks[kind]; !ok {
			return nil
		}
		e := envelope.FailFor(capability, "PLUGIN_UNAVAILABLE",
			fmt.Sprintf("%s 没有可用驱动：本机没有声明任何 %s 实例，当前命令面来自内置兜底声明（插件未安装）",
				kind, kind), s.ms())
		return e.WithHint(
			fmt.Sprintf("装 %s 插件并在 config.yaml 声明实例（plugin: %s:<driver>），之后带 --instance 调用；`loom doctor` 会列出缺失插件", kind, kind),
			map[string]any{
				"kind":            kind,
				"instances":       []string{},
				"builtin_drivers": []string{kind + ":builtin"},
				"fix":             fmt.Sprintf("loom plugin install <loom-plugin-%s-*.exe> && 在 config.yaml 加 instances.<id>.plugin: %s:<driver>", kind, kind),
			})
	}
	e := s.fail("BAD_ARGUMENT",
		fmt.Sprintf("--instance 必须指定（该 kind 本机已配置 %d 个实例）", len(ids)))
	return e.WithHint("带 --instance <id>；可用实例见 expected.instances（`loom status` 也能列）",
		map[string]any{"kind": kind, "instances": ids})
}

// instancesOfKind 返回配置里 plugin 引用属于该 kind 的实例 id（升序）。
func instancesOfKind(cfg *config.File, kind string) []string {
	var ids []string
	for i := range cfg.Instances {
		inst := cfg.Instances[i]
		k, _, err := config.ParsePluginRef(inst.Plugin)
		if err != nil || k != kind {
			continue
		}
		ids = append(ids, inst.ID)
	}
	sort.Strings(ids)
	return ids
}

// auditLog 惰性打开审计存储并写一条记录（05 §4）。
//
// 审计是**可观测记录**，不是授权层：打开失败或写失败都不阻断调用，只在
// Healthy() 里反映降级（doctor/审计自检可观测）。detail 在 audit.Store 侧统一脱敏。
// ensureAudit 惰性打开审计文件；打开失败时静默降级为无审计（不阻断调用）。
func (s *session) ensureAudit() *audit.Store {
	if s.audit == nil {
		st, err := audit.New(filepath.Join(s.env.home, "audit.jsonl"))
		if err != nil {
			return nil
		}
		s.audit = st
	}
	return s.audit
}

func (s *session) auditLog(ev audit.EventType, detail string) error {
	st := s.ensureAudit()
	if st == nil {
		return nil
	}
	return st.Log(ev, s.instance, s.pluginID, s.capability, detail)
}

// auditOutcome 记录**结果**事件（附带耗时与退出码，ADR-054）。
func (s *session) auditOutcome(ev audit.EventType, detail string, durationMS int64, exitCode int) error {
	st := s.ensureAudit()
	if st == nil {
		return nil
	}
	return st.LogOutcome(ev, s.instance, s.pluginID, s.capability, detail, durationMS, exitCode)
}

// connConfig 组装连接描述符。
//
// 值去向：
//   - DSN：`dsn` 键（凭据解析值优先于 instance.config）；file 类缺省为 root；
//   - Params：instance.config 全部键的平面化字符串（序列以 `,` 连接、嵌套用 JSON）
//     与 credentials 解析结果（同名键）并入，供插件读取 broker 列表、root、账号等；
//   - 内联凭据引用（`dsn: "env:PROD_PG_DSN"`、`brokers: ["env:KAFKA_BROKERS"]`）
//     在组装期解析为明文，明文只进本次 RPC 报文，**绝不**进插件 cmd.Env。
func (s *session) connConfig() (types.ConnConfig, error) {
	credVals, err := credentials.ResolveAll(s.inst.Credentials)
	if err != nil {
		return types.ConnConfig{}, err
	}
	// 凭据装载审计（05 §4 触发点①）：只记**键名**，不记明文值。
	if len(credVals) > 0 {
		keys := make([]string, 0, len(credVals))
		for k := range credVals {
			keys = append(keys, k)
		}
		sort.Strings(keys) // 稳定顺序，便于 diff/检索
		s.auditLog(audit.EventCredentialLoad, "keys="+strings.Join(keys, ","))
	}
	params := map[string]string{}
	for k, v := range s.inst.Config {
		if sv, ok, rerr := flattenResolved(v); rerr != nil {
			return types.ConnConfig{}, rerr
		} else if ok {
			params[k] = sv
		}
	}
	for k, v := range credVals {
		params[k] = v
	}
	dsn := credVals["dsn"]
	if dsn == "" {
		dsn = params["dsn"]
	}
	// root 是**声明式**连接事实：实例配了 root 就注入（ADR-043 去掉了
	// `if kind == "file"`）。root 的语义是"该实例可达的最外边界"，pathroot 校验
	// 与 file 插件的 base path 都读它；没配 root 的实例（db/mq）不受影响。
	if s.inst.Root != "" {
		params["root"] = s.inst.Root
		if dsn == "" {
			dsn = s.inst.Root // 文件类连接的默认寻址（04 §4.3）
		}
	}
	return types.ConnConfig{
		DSN:     dsn,
		Params:  params,
		Timeout: s.timeout,
	}, nil
}

// flattenResolved 把 config 的值转成插件可读的字符串（ADR-018）：
// 标量原样；序列以 `,` 连接（brokers 等常用）；嵌套结构用 JSON。
// 叶子字符串若是凭据引用（05 §3.1 语法）则解析为明文——序列逐元素解析后再连接
// （`["env:A","env:B"]` → "v1,v2"）。
func flattenResolved(v any) (string, bool, error) {
	switch t := v.(type) {
	case nil:
		return "", false, nil
	case string:
		rv, err := resolveInlineRef(t)
		if err != nil {
			return "", false, err
		}
		return rv, true, nil
	case bool:
		return strconv.FormatBool(t), true, nil
	case int:
		return strconv.Itoa(t), true, nil
	case int64:
		return strconv.FormatInt(t, 10), true, nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true, nil
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if sv, ok, err := flattenResolved(e); err != nil {
				return "", false, err
			} else if ok {
				parts = append(parts, sv)
			}
		}
		return strings.Join(parts, ","), true, nil
	case []string:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			sv, err := resolveInlineRef(e)
			if err != nil {
				return "", false, err
			}
			parts = append(parts, sv)
		}
		return strings.Join(parts, ","), true, nil
	default:
		if b, err := json.Marshal(v); err == nil {
			return string(b), true, nil
		}
		return "", false, nil
	}
}

// resolveInlineRef 解析内联凭据引用（05 §3.2）：`env:VAR` / `file:path` / `keyring:name`。
// 非引用形态原样返回（普通配置值不受影响）；引用解析失败 → CREDENTIAL_NOT_FOUND（fail-closed，无降级）。
func resolveInlineRef(v string) (string, error) {
	src, err := credentials.Parse(v)
	if err != nil {
		return v, nil // 不是引用语法 → 普通明文值
	}
	val, rerr := credentials.Resolve(src)
	if rerr != nil {
		return "", rerr
	}
	return val, nil
}

// runInvoke 执行流程后半段（ADR-041 元驱动）：拉起插件 → 连接 → 通用 Invoke
// → stdout 校验 → 成功信封。
//
// 能力调用统一走 `cl.RPC().InvokeOn`：capability + map 入参，插件侧 Handler.Invoke
// 分派。命令面只需构造 params（键名与 manifest 入参 schema 一致），不再为每个
// 能力写强类型请求。
//
// 错误码语义：
//   - 凭据解析失败 → CREDENTIAL_NOT_FOUND(4)；
//   - 插件拉起/握手失败 → PLUGIN_UNAVAILABLE(4)（runtime 自带 SDK 版本/超时映射）；
//   - Connect 失败 → CONNECT_FAILED(5)（插件可返回更具体的码）；
//   - 能力返回错误 → 插件错误码原样透传（含驱动自身的权限/语法错误）。
func (s *session) runInvoke(params map[string]any, write bool, detail string) *envelope.Envelope {
	// 审计写入（ADR-054 触发点④）先于插件拉起，但**不占 --timeout 预算**（ADR-112）：
	// 审计锁在慢文件系统上要等 1–7 秒，若算进调用窗口，30s 会被吃光，
	// 最后报出来的是假的 "plugin handshake timed out"。
	var auditNotes []string
	noteAudit := func(err error) {
		if err != nil {
			auditNotes = append(auditNotes, "audit: "+err.Error())
		}
	}
	withAuditNotes := func(env *envelope.Envelope) *envelope.Envelope {
		if len(auditNotes) == 0 {
			return env
		}
		env.Warnings = append(env.Warnings, auditNotes...)
		return env
	}

	// resultEvent 是本路径的结果事件名（写/非写各一套，互不混用）。
	resultEvent := audit.EventInvokeResult
	if write {
		resultEvent = audit.EventWriteResult
	}

	var invokeErr error
	if write {
		invokeErr = s.auditLog(audit.EventWriteInvoke, detail)
	} else {
		invokeErr = s.auditLog(audit.EventInvoke, detail)
	}
	noteAudit(invokeErr)
	// 尝试记录被跳过时，结果记录也一起跳过（ADR-113）：否则审计里会出现
	// 孤儿 invoke_result——链仍 valid，但"一次调用一对记录"已经被打破，
	// 按配对做统计/回放的下游会静默算错。
	skipOutcome := invokeErr != nil
	recordOutcome := func(detail string, durationMS int64, exitCode int) {
		if skipOutcome {
			return
		}
		noteAudit(s.auditOutcome(resultEvent, detail, durationMS, exitCode))
	}

	// 操作窗口从这里开始：包含插件拉起、建连、调用，不含上面的审计落盘。
	ctx, cancel := runtime.ContextWithTimeout(s.ctx, s.timeout)
	defer cancel()
	start := time.Now()

	failed := func(code, msg string) *envelope.Envelope {
		recordOutcome("failed: "+msg, time.Since(start).Milliseconds(), envelope.ExitForError(code))
		return withAuditNotes(s.fail(code, msg))
	}
	// failedFrom 保留插件给出的 error.partial（ADR-105）：多语句写中途失败时，
	// ok:false 只说"这次没成"，已应用多少是目标系统的读数，不能丢。
	failedFrom := func(err error) *envelope.Envelope {
		pe := types.FromError(err)
		env := failed(string(pe.Code), pe.Message)
		if len(pe.Partial) > 0 {
			env.Error.Partial = pe.Partial
		}
		// TIMEOUT 的 message 来自底层的 `context canceled`，它只说"没跑完"，
		// 不说"窗口有多长"——agent 只能去看 metrics.duration_ms 反推（ADR-111 R-5）。
		// 生效超时值是宿主自己解析的契约参数，属于修正位，不是目标系统原文，
		// 所以进 expected.timeout + hint，不改 message（I4）。
		return attachTimeoutFact(env, s.timeout)
	}
	connCfg, cerr := s.connConfig()
	if cerr != nil {
		return failed("CREDENTIAL_NOT_FOUND", cerr.Error())
	}

	cl, serr := runtime.Spawn(ctx, runtime.Options{
		Bin:        s.bin,
		PluginName: s.pluginID,
		ExtraEnv:   s.extraEnv,
	})
	if serr != nil {
		return attachTimeoutFact(failed(typesCode(serr), typesMsg(serr)), s.timeout)
	}
	defer cl.Close()

	if s.needConnect {
		if err := cl.RPC().Connect(ctx, s.instance, connCfg); err != nil {
			return attachTimeoutFact(failed(connectCode(err), typesMsg(err)), s.timeout)
		}
	}
	start = time.Now() // 结果事件的耗时只算"这一次调用"，不含拉起与建连
	res, err := cl.RPC().InvokeOn(ctx, s.instReq(ctx), s.capability, params)
	if err != nil {
		return failedFrom(err)
	}
	// ADR-006 / ADR-124：先等 stdout 转发排空，再回收进程。顺序反了，Kill 关 mux
	// 会把还在途的污染行一起丢掉（插件侧、宿主侧各有一段异步 copyStream）。
	cl.DrainStdout()
	cl.Kill()
	if ok, why := cl.StdoutOK(); !ok {
		return failed("PLUGIN_CRASHED", why)
	}
	recordOutcome("ok", time.Since(start).Milliseconds(), envelope.ExitOK)
	return withAuditNotes(envelope.OK(s.capability, s.instance, s.pluginID, res, s.ms()))
}

// attachTimeoutFact 给 TIMEOUT 信封补"生效超时"这一事实（ADR-111 R-5）。
//
// message 不动（I4：底层 `context canceled` 是原文）；只加 hint + expected.timeout，
// 让 agent 不必从 metrics.duration_ms 反推窗口长度。已有插件级 hint 时不覆盖。
func attachTimeoutFact(env *envelope.Envelope, timeout time.Duration) *envelope.Envelope {
	if env == nil || env.Error == nil || env.Error.Code != string(types.ErrTimeout) || env.Error.Hint != "" {
		return env
	}
	return env.WithHint(
		fmt.Sprintf("本次生效超时 %s（--timeout）；这是宿主窗口到期，不是目标系统报错——先判断窗口太小还是请求本身慢，再决定调大 --timeout 或收窄请求。metrics.duration_ms 还包含超时后的进程回收（最长 2s），不等于窗口长度", timeout),
		map[string]any{"timeout": timeout.String()})
}

// connectCode 把连接阶段错误规整为 CONNECT_FAILED（插件未给出具体码时）。
func connectCode(err error) string {
	code := typesCode(err)
	if code == "" || code == "GENERIC" {
		return "CONNECT_FAILED"
	}
	return code
}
