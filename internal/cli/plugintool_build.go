package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
)

// newPluginBuildCmd: `loom plugin build [--dir ./mydb]`（04 §7）。
//
// 读 plugin.yaml → 构建出 loom-plugin-<kind>-<driver>[.exe]（CGO_ENABLED=0，
// -ldflags "-s -w"）。产物放 --dir 下（与 plugin.yaml 同目录）。
func newPluginBuildCmd() *cobra.Command {
	var dir string
	c := &cobra.Command{
		Use:   "build [--dir ./mydb]",
		Short: "构建插件二进制（CGO_ENABLED=0）",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			abs := resolveDir(dir)
			p, err := loadPluginYAML(abs)
			if err != nil {
				emitToolFail("plugin.build", "BAD_ARGUMENT",
					"读 plugin.yaml 失败: "+err.Error(), start)
				return nil
			}
			if err := validatePluginYAML(p); err != nil {
				emitToolFail("plugin.build", "BAD_ARGUMENT", err.Error(), start)
				return nil
			}

			binName := registry.BinaryName(p.Kind, p.Driver)
			out := filepath.Join(abs, binName)

			// CGO_ENABLED=0 + -ldflags "-s -w"（06 §2：全链无 CGO，无例外）
			bcmd := exec.Command("go", "build",
				"-ldflags=-s -w", "-o", out, ".")
			bcmd.Dir = abs
			bcmd.Env = os.Environ() // build 需要完整环境（GOPROXY/PATH 等，非插件运行时）
			if b, err := bcmd.CombinedOutput(); err != nil {
				emitToolFail("plugin.build", "GENERIC",
					fmt.Sprintf("go build failed: %v\n%s", err, string(b)), start)
				return nil
			}

			envelope.Emit(envelope.OK("plugin.build", "", "", map[string]any{
				"dir":    abs,
				"binary": out,
				"name":   binName,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	pluginToolFlags(c, &dir)
	return c
}

// validatePluginYAML 校验 plugin.yaml 自洽（kind/driver/version/sdkVersion/capabilities）。
func validatePluginYAML(p *pluginYAML) error {
	if p.Kind == "" || p.Driver == "" {
		return fmt.Errorf("plugin.yaml 必须声明 kind 与 driver")
	}
	if !config.ValidKind(p.Kind) {
		return fmt.Errorf("plugin.yaml kind %q 非法（need [a-z0-9_-], non-empty）", p.Kind)
	}
	if !registry.ValidDriver(p.Driver) {
		return fmt.Errorf("plugin.yaml driver %q 非法（仅 [a-z0-9._-]，非空）", p.Driver)
	}
	if p.Version == "" {
		return fmt.Errorf("plugin.yaml 必须声明 version")
	}
	if p.SDKVersion == "" {
		return fmt.Errorf("plugin.yaml 必须声明 sdkVersion")
	}
	if len(p.Capabilities) == 0 {
		return fmt.Errorf("plugin.yaml 必须声明至少一个 capability")
	}
	return nil
}
