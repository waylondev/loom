// Package envelope 定义宿主 CLI 的唯一 stdout 信封（03 §2 权威）。
// stdout 上只能出现一行严格 JSON 信封；人类可读信息一律走 stderr。
package envelope

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/waylondev/loom/sdk/types"
)

// EnvelopeSchemaVersion 是信封形状代号（ADR-050）。
//
// 只在**破坏性形状变更**（删字段/改名/改类型/改语义，03 §6.2）时递增；
// 新增字段、新增 error.code、新增能力**不递增**（03 §6.1 兼容新增）。
const EnvelopeSchemaVersion = 1

// Envelope 是 stdout 唯一输出结构（03 §2.2）。
//
// 字段集恒定（03 §2.3「不省略字段，字段集恒定」）：成功与失败路径都必须
// 出现同一组键——`instance`/`plugin` 在豁免命令下为空串 `""`（不是缺失），
// `result`/`error` 用 null 表达"无"，`warnings` 为数组（无告警时 `[]`）。
// 因此这里刻意**不使用** omitempty（H6 同源教训：omitempty 会吃掉 0 与空串）。
type Envelope struct {
	EnvelopeVersion int      `json:"envelope_version"`
	OK              bool     `json:"ok"`
	Command         string   `json:"command"`
	Instance        string   `json:"instance"`
	Plugin          string   `json:"plugin"`
	Result          any      `json:"result"`
	Warnings        []string `json:"warnings"`
	Error           *Err     `json:"error"`
	Metrics         Metrics  `json:"metrics"`
	ExitCode        int      `json:"exit_code"`
}

// Err 是信封 error 对象（03 §3.2）。
//
// Hint / Expected 是**机器可读的修正位**（03 §6.1 兼容新增，不递增
// envelope_version）：agent 拿到失败信封后应当能直接改对下一次调用，
// 而不是拿自然语言 message 去猜、或再跑一遍 schema 才知道哪个 flag/实例名写错。
// 二者都只在"调用方自己就能改对"的场景出现，无可用修正时省略（omitempty）。
type Err struct {
	Code    string `json:"code"`
	Message string `json:"message"`

	// Hint 是一句话的修正指令（人类与模型都可直接读），例如
	// `db query 的行数上限是 --max-rows（连字符，不是 --max_rows）`。
	Hint string `json:"hint,omitempty"`

	// Expected 是给程序解析的期望值/可用取值，形状随场景固定：
	//   unknown flag   → {"given":"--max_rows","flag":"--max-rows"}（含候选时再带 "flags":[…]）
	//   unknown command→ {"given":"qery","commands":["query","write",…]}
	//   unknown instance→ {"given":"nope","instances":["app","web",…]}
	// 只在字段名稳定、取值有限时提供；不做自由文本。
	Expected any `json:"expected,omitempty"`

	// Partial 是失败前已发生的事实（ADR-105）：多语句写中途失败时，
	// 目标系统已经接受了一部分，而 ok:false 只能说明"这次调用没成功"。
	// 形状 `{"applied":N,"unit":"rows"|"statements","rolled_back":false}`，
	// 只在能读到真实计数时出现；拿不到就不填（不写"可能已写入"这种半吊子事实）。
	Partial map[string]any `json:"partial,omitempty"`
}

// WithHint 给已构造的失败信封补修正位，返回同一指针（链式用）。
//
// 不改 code/exit 语义，也不改字段集（omitempty 让"无修正"时输出与旧版逐字节一致）。
func (e *Envelope) WithHint(hint string, expected any) *Envelope {
	if e == nil || e.Error == nil {
		return e
	}
	e.Error.Hint = hint
	e.Error.Expected = expected
	return e
}

// Metrics 信封耗时（M6 golden 归一化：测试断言忽略 duration_ms）。
// duration_ms 恒出现（缺省 0），避免"键缺失"与"耗时 0"不可区分。
type Metrics struct {
	DurationMS int64 `json:"duration_ms"`
}

// lastExit 记录本进程最后一次发出信封的 exit_code。
//
// 03 §2.3 恒等规则：**进程真实退出码必等于信封内 exit_code**。命令在发完信封后
// 通常以 `return nil` 结束（信封是 stdout 载体，不是 error 通道），故退出码必须
// 由信封本身携带出来，而不是由命令返回值推断。
var (
	lastExitMu sync.Mutex
	lastExit   int
	emitted    bool
)

// stdout 默认指向进程 os.Stdout；库化嵌入（pkg/loomhost）与测试可以替换它。
// 契约不变：无论指向谁，写的一定是"恰好一行 JSON 信封"。
var (
	outMu  sync.RWMutex
	stdout io.Writer = os.Stdout
)

// SetOutput 替换信封输出目标，返回还原函数。
//
// 只给两类调用方用：① 库化嵌入（宿主被别人 import 时，信封不能直接写父进程 stdout）；
// ② 同进程内重复执行命令树的测试。命令行走 CLI 路径时不需要动它。
func SetOutput(w io.Writer) (restore func()) {
	outMu.Lock()
	prev := stdout
	stdout = w
	outMu.Unlock()
	return func() {
		outMu.Lock()
		stdout = prev
		outMu.Unlock()
	}
}

func output() io.Writer {
	outMu.RLock()
	defer outMu.RUnlock()
	return stdout
}

// recordExit 记录信封退出码（Emit 的唯一副作用之一）。
func recordExit(code int) {
	lastExitMu.Lock()
	lastExit = code
	emitted = true
	lastExitMu.Unlock()
}

// LastExit 返回最后一次发出信封的 exit_code（未发信封 → 0）。
func LastExit() int {
	lastExitMu.Lock()
	defer lastExitMu.Unlock()
	return lastExit
}

// Emitted 报告本次进程内是否已经发出过信封（供"未发信封的错误兜底"判定）。
func Emitted() bool {
	lastExitMu.Lock()
	defer lastExitMu.Unlock()
	return emitted
}

// Reset 清空投递状态（进程内多次执行命令树的测试需要；生产命令进程只跑一次）。
func Reset() {
	lastExitMu.Lock()
	lastExit = 0
	emitted = false
	lastExitMu.Unlock()
}

// marshalNoHTMLEscape 序列化信封，关掉 encoding/json 默认的 HTML 转义。
//
// 默认的 json.Marshal 会把 < > & 写成 \u003c \u003e \u0026——JSON 语义不变，
// 但 body 是 HTML/XML 时每个「<」从 1 字节变成 6 字节：真机测世界银行 300 国
// XML（body 138,058 B、5,668 个「<」）信封 202,808 B = body 的 146.9%，其中约
// 28 KB 纯属转义虚增；agent 读日志时看到的也是 \u003c 而不是原文（ADR-090）。
// 转义只防「把 JSON 塞进 HTML <script>」，本契约的 stdout 永远是给程序读的
// 单行 JSON，没有这个用途，所以关掉是净收益、且不改变任何解码结果。
func marshalNoHTMLEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	// Encoder 会追加换行；Write 自己加，避免出现空行。
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
	}
	return b, nil
}

// Write 序列化信封到 w（保证单行 JSON；stdout 只有这一行）。
func Write(w io.Writer, env *Envelope) error {
	normalize(env)
	b, err := marshalNoHTMLEscape(env)
	if err != nil {
		// 信封自身 marshaling 失败是宿主 bug——尽力输出最小信封（字段集仍恒定）
		fallback := fmt.Sprintf(`{"envelope_version":%d,"ok":false,"command":%s,"instance":"","plugin":"","result":null,"warnings":[],`+
			`"error":{"code":"GENERIC","message":"envelope marshal failed"},"metrics":{"duration_ms":0},"exit_code":1}`,
			EnvelopeSchemaVersion, jsonEscape(env.Command))
		_, werr := io.WriteString(w, fallback+"\n")
		return werr
	}
	_, err = io.WriteString(w, string(b)+"\n")
	return err
}

// normalize 补齐契约要求的字段并规整数组形态。
//
// 两件事：
//  1. `warnings` 无告警时必须是 `[]` 而不是 null；
//  2. `result` 内部的 nil 切片同理（ADR-030）。**这里而不是解码点**做归一，
//     是因为信封是所有结果的唯一汇聚点——宿主本地构造的结果（config show /
//     status / schema）根本不经过插件解码，挂在解码点必漏。
func normalize(env *Envelope) {
	env.EnvelopeVersion = EnvelopeSchemaVersion // ADR-050：单点置值，覆盖全部构造器与降级路径
	if env.Warnings == nil {
		env.Warnings = []string{}
	}
	types.NormalizeJSON(env.Result)
}

// Emit 写 stdout 信封（宿主唯一入口），并记录 exit_code 供进程退出码使用。
func Emit(env *Envelope) {
	normalize(env)
	recordExit(env.ExitCode)
	_ = Write(output(), env)
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ---- 便捷构造 ----

// OK 构造成功信封。
func OK(command, instance, plugin string, result any, durationMS int64) *Envelope {
	return &Envelope{
		OK:       true,
		Command:  command,
		Instance: instance,
		Plugin:   plugin,
		Result:   result,
		Warnings: []string{},
		Metrics:  Metrics{DurationMS: durationMS},
		ExitCode: ExitOK,
	}
}

// Fail 构造失败信封。
func Fail(command, code, message string, exitCode int, durationMS int64) *Envelope {
	return &Envelope{
		OK:       false,
		Command:  command,
		Warnings: []string{},
		Error:    &Err{Code: code, Message: message},
		Metrics:  Metrics{DurationMS: durationMS},
		ExitCode: exitCode,
	}
}

// FailFor 按 error.code 的稳定映射构造失败信封（08 §4 code→exit 全映射）。
func FailFor(command, code, message string, durationMS int64) *Envelope {
	return Fail(command, code, message, ExitForError(code), durationMS)
}

// FailOn 构造**能力命令**的失败信封：带上 instance/plugin 定位信息。
//
// 03 §2.3 只要求豁免命令（version/status/…）的 instance/plugin 为空串；
// 能力命令即使失败，agent 也必须知道是哪个实例/插件出的问题——否则
// `db.query` 失败后无从判断"该改哪个 instance 的配置"。
func FailOn(command, instance, plugin, code, message string, durationMS int64) *Envelope {
	env := FailFor(command, code, message, durationMS)
	env.Instance = instance
	env.Plugin = plugin
	return env
}
