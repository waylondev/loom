package cli

import (
	"os"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// newEchoCmd: `loom echo <message> --instance <name>`（M1 链路验证）。
//
// 信封：{ok:true, command:"echo.echo", instance, plugin:"echo-echo", result:{message:"echo: hello"}}
//
// echo 与 db/mq/file **共用 session 这一条标准插件流程**（08 §2.1 / ADR-011/012）：
// manifest 校验、能力声明二分、最小环境、stdout 纯净校验全部一致，
// 不给插件作者留下"抄 echo 抄出一条旁路"的样板。
func newEchoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "echo <message>",
		Short: "调用 echo 测试插件（M1 链路验证）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			msg := args[0]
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

			envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
				got, err := cl.RPC().Echo(s.ctx, msg)
				if err != nil {
					return nil, err
				}
				return &types.EchoResp{Message: got}, nil
			}))
			return nil
		},
	}
}

// instanceFlag 读 --instance（缺省空串；命令以 instance 寻址，ADR-008）。
func instanceFlag(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("instance")
	return v
}
