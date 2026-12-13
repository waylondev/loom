package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		Args:  noPositional,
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
					fmt.Sprintf("go build failed: %v\n%s%s", err, string(b), buildFailHint(string(b))), start)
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

// buildFailHint 给 go build 的常见失败补一句「下一步」（09 §8.49）：
// `plugin init` 的骨架只有 require、没有 go.sum，在仓库外（无 go.work 解析）
// 直接 build 会报 `missing go.sum entry`；原始 go 输出不含怎么修，人工得去
// plugin-guide §6 才看到。这里只补提示，不替用户跑 tidy（构建命令不改工程文件）。
func buildFailHint(output string) string {
	if strings.Contains(output, "missing go.sum entry") {
		return "\n提示：该目录缺少 go.sum —— 先在插件目录执行 go mod tidy（或按 plugin-guide §1 第 2 步改用已发布的 SDK 版本），再 loom plugin build。"
	}
	return ""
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
