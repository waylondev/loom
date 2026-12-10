package cli

import (
	"os"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
)

// newEchoCmd: `loom echo <message> --instance <name>`（M1 链路验证）。
//
// 信封：{ok:true, command:"echo.echo", instance, plugin:"echo-echo", result:{message:"echo: hello"}}
//
// echo 与 db/mq/file **共用 session 这一条标准插件流程**（08 §2.1 / ADR-011/012）：
// manifest 校验、能力声明二分、最小环境、stdout 纯净校验全部一致，
// 不给插件作者留下"抄 echo 抄出一条旁路"的样板。
//
// echo 是唯一保留静态命令面的能力：它的入参 message 是**位置参数**（非 flag），
// 且是 M1 测试专用 kind（非生态），故不并入动态命令树（dynamic.go 的 flag 推导
// 不覆盖位置参数语义）。
func newEchoCmd() *cobra.Command {
	var msgFlag string
	cmd := &cobra.Command{
		Use:   "echo <message>",
		Short: "调用 echo 测试插件（M1 链路验证）",
		// 位置参数与 `--message` 二选一（ADR-091）。schema 里 echo.echo 的入参叫
		// `message`，agent 照 schema 拼 `--message` 会被 cobra 判"未知 flag"，
		// 而 expected.flags 里只有通用 flag——它据此永远拼不出正确调用。
		// 位置写法保留（给人），flag 写法补上（给按 schema 办事的 agent）。
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			flagGiven := cmd.Flags().Changed("message")
			switch {
			case len(args) == 1 && flagGiven:
				envelope.Emit(sessionFail("echo.echo", "BAD_ARGUMENT",
					"message 给了两次：位置参数 <message> 与 --message 只能二选一"))
				return nil
			case len(args) == 0 && !flagGiven:
				// 其余 BAD_ARGUMENT 都带 hint（03 §3.2：给得出下一步就别让调用方猜），
				// 这一条此前漏了——按 schema 办事的 agent 只会看到一句自然语言。
				envelope.Emit(sessionFail("echo.echo", "BAD_ARGUMENT",
					"缺少 message：用位置参数 `loom echo <message>` 或 `--message <text>`").
					WithHint("echo 必填 message；照 schema 直接给 --message <text>", map[string]any{"flag": "--message"}))
				return nil
			}
			msg := msgFlag
			if len(args) == 1 {
				msg = args[0]
			}
			s, fail := newSession(cmd, "echo", "echo.echo", instanceFlag(cmd))
			if fail != nil {
				envelope.Emit(fail)
				return nil
			}
			defer s.cancel()

			if fail := s.bind(); fail != nil {
				envelope.Emit(fail)
				return nil
			}
			// echo 无连接语义：跳过 Connect 前置，其余步骤与 db/mq/file 完全一致
			s.needConnect = false
			// 环境最小化白名单：仅注入混沌开关（T9：仍不继承宿主环境）
			if os.Getenv("LOOM_ECHO_CHAOS") == "1" {
				s.extraEnv = append(s.extraEnv, "LOOM_ECHO_CHAOS=1")
			}

			envelope.Emit(s.runInvoke(map[string]any{"message": msg}, false, "message="+msg))
			return nil
		},
	}
	cmd.Flags().StringVar(&msgFlag, "message", "", "消息文本（等价于位置参数 <message>；两者只能给一个）")
	return cmd
}

// sessionFail 造一条"还没进 session"的失败信封（参数层错误，instance 为空）。
func sessionFail(capability, code, msg string) *envelope.Envelope {
	return envelope.FailFor(capability, code, msg, 0)
}

// instanceFlag 读 --instance（缺省空串；命令以 instance 寻址，ADR-008）。
func instanceFlag(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("instance")
	return v
}
