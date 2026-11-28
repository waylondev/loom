package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/credentials"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/policy"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// session 是一次能力调用的完整执行上下文。
//
// **这是 08 §2.1「标准插件流程」的唯一实现**（一切皆插件 · 宿主零驱动）。
// 流程按"宿主可得信息的确定性"分三层（ADR-020：校验分层，错误优先级单调）：
//
//	L1 实例解析（newSession）：--instance → config.Load → findInstance → parseRef
//	L2 本地守卫（调用方在 newSession 之后、bind 之前）：
//	   guardGeneric（参数形状/限额）、resolvePath（file root 边界，05 §1.7）
//	   —— 只依赖 config，**不依赖插件是否安装**，故 PATH_VIOLATION/BAD_ARGUMENT
//	   不会被 PLUGIN_UNAVAILABLE 掩盖
//	L3 插件绑定（bind）：registry.Find → registry.ReadManifest → 能力声明二分
//	L4 方言守卫 + 策略（调用方在 bind 之后）：guardSQL（需 manifest guard.sql_param
//	   / guard.dialect，ADR-013）→ policy 维度放行（宿主强制，插件无判定权）
//	L5 执行（run）：runtime.Spawn（最小环境 + cookie）→ RPC Connect
//	   → 能力 RPC（Plugin.*）→ stdout 纯净校验（ADR-006）→ 单 JSON 信封
//
// db / mq / file / echo 四类命令只提供**命令面**（flag → 请求）与**能力语义**
// （哪些参数进守卫、哪些维度进策略），不各自复制这条流程——新增 kind/驱动
// 只需接线命令到 session，不新增执行路径（ADR-014 的落地前提）。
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
}

// newSession 执行 L1（不拉起进程、不定位插件）：解析实例、装配超时上下文。
//
// 此阶段只读 config，因此调用方可紧接着做 L2 本地守卫，
// 让参数/路径结论先于插件定位产生（ADR-020）。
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
		return nil, envelope.FailFor(capability, "BAD_ARGUMENT",
			"--instance 必须指定（ADR-008：命令以 instance 寻址）", s.ms())
	}

	var err error
	s.cfg, err = config.Load(s.env.cfgPath)
	if err != nil {
		return nil, s.fail("BAD_ARGUMENT", "load config failed: "+err.Error())
	}
	s.inst = findInstance(s.cfg, instance)
	if s.inst == nil {
		// 03 §3.1：实例不存在 → UNKNOWN_INSTANCE（exit 2）
		return nil, s.fail("UNKNOWN_INSTANCE",
			fmt.Sprintf("instance %q not configured", instance))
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

	s.timeout = mustTimeout(cmd)
	s.ctx, s.cancel = runtime.ContextWithTimeout(rootCtx, s.timeout)
	return s, nil
}

// bind 执行 L3：定位插件二进制、读取并校验 manifest、校验能力声明。
// 放在 L2 本地守卫之后 —— 插件安装状态不得掩盖参数/路径结论（ADR-020）。
func (s *session) bind() *envelope.Envelope {
	var err error
	if s.bin, err = registry.Find(s.kind, s.driver, s.env.pluginDir); err != nil {
		return s.fail("PLUGIN_UNAVAILABLE", err.Error())
	}
	if s.manifest, err = registry.ReadManifest(s.bin, nil); err != nil {
		return s.fail("PLUGIN_UNAVAILABLE", "read manifest failed: "+err.Error())
	}
	// 能力声明二分（05 §2.3）：未声明 → SERVICE_NOT_AVAILABLE(4)
	if !hasCap(s.manifest.Capabilities, s.capability) {
		return s.fail("SERVICE_NOT_AVAILABLE",
			"capability "+s.capability+" 未由插件 "+s.inst.Plugin+" 声明")
	}
	return nil
}

// ms 返回耗时（信封 metrics）。
func (s *session) ms() int64 { return time.Since(s.start).Milliseconds() }

// fail 构造本会话的失败信封（带 instance/plugin 定位，03 §2.3 只对豁免命令留空）。
func (s *session) fail(code, msg string) *envelope.Envelope {
	return envelope.FailOn(s.capability, s.instance, s.pluginID, code, msg, s.ms())
}

// connConfig 组装连接描述符（04 §4.1 + ADR-018）。
//
// 值去向：
//   - DSN：`dsn` 键（凭据解析值优先于 instance.config）；file 类缺省为 root；
//   - Params：instance.config 全部键的平面化字符串（序列以 `,` 连接、嵌套用 JSON）
//     与 credentials 解析结果（同名键）并入，供插件读取 broker 列表、root、账号等；
//   - 内联凭据引用（05 §3.2：`dsn: "env:PROD_PG_DSN"`、`brokers: ["env:KAFKA_BROKERS"]`）
//     在组装期解析为明文，明文只进本次 RPC 报文，**绝不**进插件 cmd.Env（T9）；
//   - WriteAllowed：宿主策略计算结果（N5；插件只得到结论）。
func (s *session) connConfig(writeAllowed bool) (types.ConnConfig, error) {
	credVals, err := credentials.ResolveAll(s.inst.Credentials)
	if err != nil {
		return types.ConnConfig{}, err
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
	if s.kind == "file" {
		params["root"] = s.inst.Root
		if dsn == "" {
			dsn = s.inst.Root // 文件类连接的默认寻址（04 §4.3）
		}
	}
	return types.ConnConfig{
		DSN:          dsn,
		Params:       params,
		WriteAllowed: writeAllowed,
		Timeout:      s.timeout,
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

// policyPath 解析写策略路径（05 §2 来源顺序）：LOOM_WRITE_POLICY 优先，其次默认路径。
func policyPath(home string) string {
	if v := os.Getenv("LOOM_WRITE_POLICY"); v != "" {
		return v
	}
	return filepath.Join(home, "write-policy.yaml")
}

// loadWritePolicy 读取写策略（05 §2 来源顺序：LOOM_WRITE_POLICY → 默认路径 → 无=全只读）。
// 解析失败/策略非法 → POLICY_INVALID(1)，拒绝执行（R1 fail-closed）。
func (s *session) loadWritePolicy() (*policy.Policy, *envelope.Envelope) {
	p, err := policy.Load(policyPath(s.env.home))
	if err != nil {
		return nil, s.fail("POLICY_INVALID", "write policy invalid (R1): "+err.Error())
	}
	return p, nil
}

// run 执行流程后半段：拉起插件 → 连接 → 能力 RPC → stdout 校验 → 成功信封。
//
// 错误码语义：
//   - 凭据解析失败 → CREDENTIAL_NOT_FOUND(4)；
//   - 插件拉起/握手失败 → PLUGIN_UNAVAILABLE(4)（runtime 自带 SDK 版本/超时映射）；
//   - Connect 失败 → CONNECT_FAILED(5)（插件可返回更具体的码，ADR-017 保真）；
//   - 能力返回错误 → 插件错误码原样透传（ADR-017）。
func (s *session) run(writeAllowed bool, call func(*runtime.Client) (any, error)) *envelope.Envelope {
	connCfg, cerr := s.connConfig(writeAllowed)
	if cerr != nil {
		return s.fail("CREDENTIAL_NOT_FOUND", cerr.Error())
	}

	cl, serr := runtime.Spawn(s.ctx, runtime.Options{
		Bin:        s.bin,
		PluginName: s.pluginID,
		ExtraEnv:   s.extraEnv,
	})
	if serr != nil {
		return s.fail(typesCode(serr), serr.Error())
	}
	defer cl.Close()

	if s.needConnect {
		if err := cl.RPC().Connect(s.ctx, s.instance, connCfg); err != nil {
			return s.fail(connectCode(err), err.Error())
		}
	}
	res, err := call(cl)
	if err != nil {
		return s.fail(typesCode(err), err.Error())
	}
	// ADR-006：先回收进程（管道 EOF 排空全部输出）再判 stdout 污染，
	// 避免"RPC 先返回、污染数据后到"的竞态漏判。
	cl.Kill()
	if ok, why := cl.StdoutOK(); !ok {
		return s.fail("PLUGIN_CRASHED", why)
	}
	return envelope.OK(s.capability, s.instance, s.pluginID, res, s.ms())
}

// connectCode 把连接阶段错误规整为 CONNECT_FAILED（插件未给出具体码时）。
func connectCode(err error) string {
	code := typesCode(err)
	if code == "" || code == "GENERIC" {
		return "CONNECT_FAILED"
	}
	return code
}
