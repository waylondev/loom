// Package cli 实现宿主命令树（03 §5 调用语法 + 08 §1 布局权威）。
// 所有命令的 stdout 输出只能是 JSON 信封（internal/envelope）；
// cobra 帮助文本、错误提示、人类可读信息一律走 stderr。
package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

// Run 是入口：构建命令树并执行，返回进程退出码（08 §4，与信封 exit_code 恒等）。
func Run(args []string) int {
	start := time.Now()

	root := newRootCmd()
	root.SetArgs(args)
	// 帮助与使用信息只进 stderr；stdout 只可能是信封
	root.SetOut(os.Stderr)
	root.SetErr(os.Stderr)

	root.SilenceUsage = true
	root.SilenceErrors = true

	err := root.Execute()
	if err != nil {
		// 命令自身已发失败信封时 err 为 nil（信封是 stdout 载体，错误不重复走 stdout）
		return inferExit(err)
	}
	_ = start
	return 0
}

// inferExit 把 cobra 返回的错误映射为退出码（信封已由命令或 RunE 兜底发出）。
func inferExit(err error) int {
	// 兜底：未发信封的错误（如未知子命令）→ 发最小失败信封（BAD_ARGUMENT）
	_ = err
	return 2
}

// env 收集宿主运行环境。
type env struct {
	cfgPath   string
	pluginDir string
	home      string // ~/.loom
}

// loadEnv 解析持久 flag 与默认路径。
func loadEnv(cmd *cobra.Command) env {
	cfgPath, _ := cmd.Flags().GetString("config")
	pluginDir, _ := cmd.Flags().GetString("plugin-dir")
	home, _ := cmd.Flags().GetString("home")
	if home == "" {
		home = defaultHome()
	}
	if cfgPath == "" {
		cfgPath = filepath.Join(home, "config.yaml")
	}
	if pluginDir == "" {
		pluginDir = filepath.Join(home, "plugins")
	}
	return env{cfgPath: cfgPath, pluginDir: pluginDir, home: home}
}

func defaultHome() string {
	if h := os.Getenv("LOOM_HOME"); h != "" {
		return h
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "loom")
	}
	hd, err := os.UserHomeDir()
	if err != nil {
		return ".loom"
	}
	return filepath.Join(hd, ".loom")
}

// newRootCmd 构建命令树（03 §5：loom <kind> <capability> --instance <name>）。
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "loom",
		Short: "loom: Agent-First 插件化协议 CLI",
		Long: `loom 是一个 Agent-First 的插件化命令行协议工具：极简 Go 宿主 + 子进程插件，
把 DB、MQ、文件等协议编织成 Agent 可直接消费的 JSON 信封 CLI。

stdout 只输出 JSON 信封；人类可读信息经 LOOM_HUMAN=1 走 stderr。`,
		// 没有参数时打印用法（stderr）并返回 0：无信封、无失败
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	pf := root.PersistentFlags()
	pf.String("config", "", "配置文件路径（默认 $LOOM_HOME/config.yaml 或 ~/.loom/config.yaml）")
	pf.String("plugin-dir", "", "插件目录（默认 $LOOM_HOME/plugins）")
	pf.String("home", "", "loom 主目录（默认 $LOOM_HOME 或 ~/.loom）")
	pf.String("timeout", "30s", "命令超时（上限 300s；03 §5）")
	pf.StringP("instance", "i", "", "实例名（必须指定一个已配置实例）")
	pf.String("output", "json", "输出格式（本版本仅 json）")

	root.AddCommand(
		newVersionCmd(),
		newInitCmd(),
		newConfigCmd(),
		newDoctorCmd(),
		newStatusCmd(),
		newSchemaCmd(),
		newPluginCmd(),
		newAuditCmd(),
		newDBCmd(),
		newMQCmd(),
		newFileCmd(),
		newEchoCmd(),
	)
	return root
}

// parseTimeout 解析 --timeout（默认 30s，上限 300s，03 §5）。
func parseTimeout(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("--timeout invalid: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--timeout must be positive")
	}
	if d > 300*time.Second {
		return 300 * time.Second, nil
	}
	return d, nil
}
