// Package envelope 定义宿主 CLI 的唯一 stdout 信封（03 §2 权威）。
// stdout 上只能出现一行严格 JSON 信封；人类可读信息一律走 stderr。
package envelope

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// Envelope 是 stdout 唯一输出结构（03 §2.2）。
// 成功与失败都必须恰好发出一封（exit_code 恒在，omitempty 不可加）。
type Envelope struct {
	OK       bool      `json:"ok"`
	Command  string    `json:"command,omitempty"`
	Instance string    `json:"instance,omitempty"`
	Plugin   string    `json:"plugin,omitempty"`
	Result   any       `json:"result,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
	Error    *Err      `json:"error,omitempty"`
	Metrics  Metrics   `json:"metrics"`
	ExitCode int       `json:"exit_code"`
}

// Err 是信封 error 对象（03 §3.2）。
type Err struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Metrics 信封耗时（M6 golden 归一化：测试断言忽略 duration_ms）。
type Metrics struct {
	DurationMS int64 `json:"duration_ms,omitempty"`
}

// Write 序列化信封到 w（保证单行 JSON；stdout 只有这一行）。
func Write(w io.Writer, env *Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		// 信封自身 marshaling 失败是宿主 bug——尽力输出最小信封
		fallback := fmt.Sprintf(`{"ok":false,"command":"%s","error":{"code":"GENERIC","message":"envelope marshal failed"},"exit_code":1}`,
			jsonEscape(env.Command))
		_, werr := io.WriteString(w, fallback+"\n")
		return werr
	}
	_, err = io.WriteString(w, string(b)+"\n")
	return err
}

// Emit 写 stdout 信封（宿主唯一入口）。
func Emit(env *Envelope) {
	_ = Write(os.Stdout, env)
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
		Metrics:  Metrics{DurationMS: durationMS},
		ExitCode: ExitOK,
	}
}

// Fail 构造失败信封。
func Fail(command, code, message string, exitCode int, durationMS int64) *Envelope {
	return &Envelope{
		OK:      false,
		Command: command,
		Error:   &Err{Code: code, Message: message},
		Metrics: Metrics{DurationMS: durationMS},
		ExitCode: exitCode,
	}
}