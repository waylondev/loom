package cli

import (
	"context"
	"os"
	"time"

	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// echoExists 是 echo 插件名称（kind=echo,driver=echo）。
const echoName = "echo-echo"

// newEchoCmd: `loom echo <message>`（测试专用；M1 打通链路）
// 用法：loom echo "hello" --instance main
// 信封：{ok:true, command:"echo.echo", instance, plugin:"echo-echo", result:{message:"echo: hello"}}
func newEchoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "echo <message>",
		Short: "调用 echo 测试插件（M1 链路验证）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			instance := instanceFlag(cmd)

			// 解析 --timeout
			tv, terr := cmd.Flags().GetString("timeout")
			if terr != nil {
				tv = "30s"
			}
			timeout, err := parseTimeout(tv)
			if err != nil {
				envelope.Emit(envelope.Fail("echo.echo", "BAD_ARGUMENT", err.Error(),
					envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}

			// 定位插件
			bin, err := locatePlugin(env.pluginDir, "echo", "echo")
			if err != nil {
				envelope.Emit(envelope.Fail("echo.echo", "PLUGIN_UNAVAILABLE", err.Error(),
					envelope.ExitPluginUnavailable, time.Since(start).Milliseconds()))
				return nil
			}

			ctx, cancel := runtime.ContextWithTimeout(context.Background(), timeout)
			defer cancel()

			// 环境最小化白名单：仅注入混沌开关（T9）
			extraEnv := []string{}
			if os.Getenv("LOOM_ECHO_CHAOS") == "1" {
				extraEnv = append(extraEnv, "LOOM_ECHO_CHAOS=1")
			}

			cl, err := runtime.Spawn(ctx, runtime.Options{
				Bin:        bin,
				PluginName: echoName,
				ExtraEnv:   extraEnv,
			})
			if err != nil {
				envelope.Emit(envelope.Fail("echo.echo", typesCode(err), err.Error(),
					envelope.ExitForError(typesCode(err)), time.Since(start).Milliseconds()))
				return nil
			}
			defer cl.Close()

			msg := args[0]
			got, rerr := cl.RPC().Echo(ctx, msg)
			if rerr != nil {
				code := typesCode(rerr)
				envelope.Emit(envelope.Fail("echo.echo", code, rerr.Error(),
					envelope.ExitForError(code), time.Since(start).Milliseconds()))
				return nil
			}

			// ADR-006 stdout 纯净校验：先回收插件进程（管道 EOF 后 io.Copy
			// 已排空全部输出），再判污染——避免 RPC 先于插件直写数据到达的竞态。
			cl.Kill()
			if ok, why := cl.StdoutOK(); !ok {
				envelope.Emit(envelope.Fail("echo.echo", "PLUGIN_CRASHED", why,
					envelope.ExitPluginUnavailable, time.Since(start).Milliseconds()))
				return nil
			}

			envelope.Emit(envelope.OK("echo.echo", instance, echoName,
				map[string]any{"message": got}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// instanceFlag 读 --instance（缺省空串；echo 无 instance 也能跑但规范要求配置实例）。
func instanceFlag(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("instance")
	return v
}
