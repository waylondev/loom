package cli

import (
	"os"
	"time"

	"github.com/loom-cli/loom/internal/envelope"
	"github.com/spf13/cobra"
)

// version 在构建期注入（-ldflags "-X main.version=..." 未必可用，内联默认即可）。
var version = "0.1.0"

// newVersionCmd: `loom version`（豁免命令：instance/plugin 空串，03 §2.3）
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "显示宿主版本",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			_ = env
			envelope.Emit(envelope.OK("version", "", "", map[string]any{
				"version": version,
				"go":      goVersion(),
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// newInitCmd: `loom init`（豁免命令）生成最小配置骨架（不覆盖已存在）。
func newInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "初始化 loom 主目录与最小配置文件",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			var warnings []string

			if err := os.MkdirAll(env.pluginDir, 0o755); err != nil {
				warnings = append(warnings, "plugin dir create failed: "+err.Error())
			}

			created := false
			if _, err := os.Stat(env.cfgPath); err == nil {
				warnings = append(warnings, "config already exists, keep untouched")
			} else {
				content := `# loom 最小配置骨架。
# instances 是映射；plugin 写 "kind:driver"（如 db:file）；config 是该驱动的参数。
version: 1
instances: []
`
				if werr := os.WriteFile(env.cfgPath, []byte(content), 0o600); werr != nil {
					warnings = append(warnings, "write config failed: "+werr.Error())
				} else {
					created = true
				}
			}

			envOut := envelope.OK("init", "", "", map[string]any{
				"home":       env.home,
				"config":     env.cfgPath,
				"plugin_dir": env.pluginDir,
				"created":    created,
			}, time.Since(start).Milliseconds())
			envOut.Warnings = warnings
			envelope.Emit(envOut)
			return nil
		},
	}
}

// newConfigCmd: `loom config show`（豁免命令）查看配置（凭据脱敏，05 §3.3）。
func newConfigCmd() *cobra.Command {
	var reveal bool
	c := &cobra.Command{
		Use:   "config",
		Short: "查看/管理配置",
	}
	show := &cobra.Command{
		Use:   "show",
		Short: "显示配置摘要（凭据默认脱敏）",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			cfg, err := loadConfig(env.cfgPath)
			if err != nil {
				envelope.Emit(envelope.Fail("config.show", "BAD_ARGUMENT",
					"load config failed: "+err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("config.show", "", "", redactConfig(cfg, reveal), time.Since(start).Milliseconds()))
			return nil
		},
	}
	show.Flags().BoolVar(&reveal, "reveal", false, "显示明文凭据（风险提示）")
	c.AddCommand(show)
	return c
}
