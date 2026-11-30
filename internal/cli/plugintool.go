package cli

import (
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
	"gopkg.in/yaml.v3"
)

// ---- plugin.yaml：作者侧工程文件（04 §3 条款 7）----

// pluginYAML 是 plugin.yaml 的结构（04 §3.7 权威；`loom plugin init` 生成，
// `loom plugin build` 折算进运行期 manifest）。
//
// 刻意**不含** readOnly/guard 字段（ADR-027：授权归目标系统，宿主不表达）。
type pluginYAML struct {
	APIVersion   string   `yaml:"apiVersion"`
	Kind         string   `yaml:"kind"`
	Driver       string   `yaml:"driver"`
	Binary       string   `yaml:"binary"`
	Version      string   `yaml:"version"`
	SDKVersion   string   `yaml:"sdkVersion"`
	Description  string   `yaml:"description"`
	Capabilities []string `yaml:"capabilities"`
}

// ---- plugin 生态子命令（04 §7 权威）----

// addPluginTools 把 init/build/install/uninstall/check/adopt 挂到 plugin 命令下。
func addPluginTools(root *cobra.Command) {
	root.AddCommand(
		newPluginInitCmd(),
		newPluginBuildCmd(),
		newPluginInstallCmd(),
		newPluginUninstallCmd(),
		newPluginCheckCmd(),
		newPluginAdoptCmd(),
	)
}

// pluginToolFlags 是 init/build/install 共用的 --dir flag。
func pluginToolFlags(c *cobra.Command, dir *string) {
	c.Flags().StringVar(dir, "dir", ".", "插件项目目录（含 plugin.yaml）")
}

// ensureDir 确保目录存在。
func ensureDir(dir string) error { return os.MkdirAll(dir, 0o755) }

// resolveDir 把 --dir 归一为绝对路径。
func resolveDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// emitToolFail 发 plugin.* 命令的失败信封（豁免命令 instance/plugin 空串）。
func emitToolFail(cmd, code, msg string, start time.Time) {
	envelope.Emit(envelope.Fail(cmd, code, msg, envelope.ExitForError(code),
		time.Since(start).Milliseconds()))
}

// loadPluginYAML 读并解析 plugin.yaml（严格：字段缺失报错）。
func loadPluginYAML(dir string) (*pluginYAML, error) {
	b, err := os.ReadFile(filepath.Join(dir, "plugin.yaml"))
	if err != nil {
		return nil, err
	}
	var p pluginYAML
	if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	return &p, nil
}
