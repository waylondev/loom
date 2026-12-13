package cli

import (
	"errors"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
)

// version 在构建期注入（-ldflags "-X main.version=..." 未必可用，内联默认即可）。
// 这里必须是**当前发布版本**：release-package.sh 的 auto 模式直接读这一行，
// 源码里写着旧版本、产物却叫新版本，是本仓库曾经踩过的坑（v0.1.8 的二进制报 0.1.7）。
var version = "0.5.14"

// newVersionCmd: `loom version`（豁免命令：instance/plugin 空串，03 §2.3）
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "显示宿主版本",
		Args:  noPositional,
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
		Args:  noPositional,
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
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			cfg, err := loadConfig(env.cfgPath)
			if err != nil {
				// 与 status/db 同一口径（ADR-111 R-4）：配置坏掉是 CONFIG_INVALID，
				// 不是"参数错"；只有"文件不存在"才是 ok + warning（那是首启的正常状态）。
				envelope.Emit(envelope.Fail("config.show", "CONFIG_INVALID",
					err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			// 缺文件时 loadConfig 交回空配置（config show 应能回答"没有配置"），
			// 但必须告知 agent——否则"配置为空"与"配置文件不存在"无法区分。
			var warnings []string
			if _, serr := os.Stat(env.cfgPath); errors.Is(serr, os.ErrNotExist) {
				warnings = append(warnings, "config file not found: "+env.cfgPath)
			}
			e := envelope.OK("config.show", "", "", redactConfig(cfg, reveal), time.Since(start).Milliseconds())
			e.Warnings = warnings
			envelope.Emit(e)
			return nil
		},
	}
	show.Flags().BoolVar(&reveal, "reveal", false, "显示明文凭据（风险提示）")
	c.AddCommand(show)
	attachGroupRunE(c)
	return c
}


