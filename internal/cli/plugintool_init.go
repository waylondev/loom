package cli

import (
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// newPluginInitCmd: `loom plugin init --kind db --driver mydb [--dir ./mydb]`（04 §7）。
//
// 生成可运行骨架：plugin.yaml + go.mod + main.go + main_test.go。
// 骨架实现对应 kind 的**读接口**（mock 后端），`go vet` / `go test` 立即可过；
// 第三方作者在此之上替换 mock 连接为真实驱动（04 §4 各接口）。
func newPluginInitCmd() *cobra.Command {
	var kind, driver, dir string
	c := &cobra.Command{
		Use:   "init --kind <kind> --driver <name> [--dir ./mydb]",
		Short: "生成插件项目骨架（plugin.yaml + go.mod + main.go）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			if kind == "" || driver == "" {
				emitToolFail("plugin.init", "BAD_ARGUMENT",
					"必须指定 --kind 与 --driver", start)
				return nil
			}
			if !config.ValidKind(kind) {
				emitToolFail("plugin.init", "BAD_ARGUMENT",
					fmt.Sprintf("--kind %q 非法（need [a-z0-9_-], non-empty）", kind), start)
				return nil
			}
			if !registry.ValidDriver(driver) {
				emitToolFail("plugin.init", "BAD_ARGUMENT",
					fmt.Sprintf("--driver %q 非法（仅 [a-z0-9._-]，非空）", driver), start)
				return nil
			}

			abs := resolveDir(dir)
			// 已存在 plugin.yaml → 拒绝覆盖（防误伤作者工程）
			if _, err := os.Stat(filepath.Join(abs, "plugin.yaml")); err == nil {
				emitToolFail("plugin.init", "BAD_ARGUMENT",
					"plugin.yaml 已存在，拒绝覆盖（换一个 --dir）", start)
				return nil
			}
			if err := ensureDir(abs); err != nil {
				emitToolFail("plugin.init", "GENERIC", err.Error(), start)
				return nil
			}

			files, err := scaffoldPlugin(abs, kind, driver)
			if err != nil {
				emitToolFail("plugin.init", "GENERIC", err.Error(), start)
				return nil
			}

			envelope.Emit(envelope.OK("plugin.init", "", "", map[string]any{
				"dir":       abs,
				"kind":      kind,
				"driver":    driver,
				"binary":    registry.BinaryName(kind, driver),
				"generated": files,
				"next":      []string{"编辑 main.go 实现接口", "loom plugin build --dir " + abs, "loom plugin install --dir " + abs},
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	c.Flags().StringVar(&kind, "kind", "", "插件 kind（db|mq|file）")
	c.Flags().StringVar(&driver, "driver", "", "插件 driver 名（[a-z0-9._-]）")
	pluginToolFlags(c, &dir)
	return c
}

// scaffoldPlugin 生成骨架文件，返回生成的文件名列表。
func scaffoldPlugin(dir, kind, driver string) ([]string, error) {
	bin := registry.BinaryName(kind, driver)
	p := pluginYAML{
		APIVersion:   "loom/v1",
		Kind:         kind,
		Driver:       driver,
		Binary:       bin,
		Version:      "0.1.0",
		SDKVersion:   sdkVersionConst(),
		Description:  "TODO: 描述这个插件做什么",
		Capabilities: defaultCaps(kind),
	}
	py, err := yamlMarshal(p)
	if err != nil {
		return nil, err
	}

	files := map[string]string{
		"plugin.yaml":         string(py),
		"go.mod":              goModTemplate(kind, driver),
		"main.go":             mainGoTemplate(kind, driver),
		"main_test.go":        mainTestTemplate(kind, driver),
		"plugin.example.yaml": pluginExampleYAML(kind, driver),
	}

	written := []string{}
	for name, content := range files {
		// 生成的 Go 代码必须**开箱 gofmt 合规**（门禁第一条就是 gofmt -l 为空），
		// 而模板里的缩进靠人肉对齐迟早会偏——交给 go/format 定形，这样"生成即合规"
		// 是机制而不是纪律。
		if strings.HasSuffix(name, ".go") {
			src, err := format.Source([]byte(content))
			if err != nil {
				return written, fmt.Errorf("%s: %w", name, err)
			}
			content = string(src)
		}
		full := filepath.Join(dir, name)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return written, err
		}
		written = append(written, name)
	}
	return written, nil
}

// sdkVersionConst 返回骨架 manifest 里声明的 SDK 版本（握手口径，单一事实源：types.SDKVersion）。
func sdkVersionConst() string { return types.SDKVersion }

// sdkModuleVersion 是骨架 go.mod 里 require 的**模块版本**，与握手常量是两个号。
//
// 为什么必须分开：模块版本由 `sdk/vX.Y.Z` tag 决定（Go 的子模块版本），已发布过的号
// 不能回收——仓库里 sdk/v0.3.0 已发、代理上能 `go get`，所以下一次发布只能往后排
// （v0.3.1…）。而 types.SDKVersion 是**协议兼容口径**，插件二进制与宿主靠它握手，
// 动它会让已装的插件全部 SDK_VERSION_MISMATCH。两者混用一个常量，要么改握手号
// 打断存量插件，要么让 go.mod 指向一个已发布/更旧的模块版本，两头都不对。
// 两条约束同时成立才叫"能用"：
//  1. 必须是**已发布**的 tag —— 指向未发布的号（如 sdk/v0.3.1）时 `go mod tidy` 会失败，
//     而且 GOPROXY 落空后还会转去 git ls-remote，一路卡到超时（实测 300 s 才报错）。
//     骨架的价值是"生成即可 tidy"，所以这里只写代理上真能解析的版本。
//  2. 必须与握手号分开演进（见上）。
//
// 发布 sdk/v0.3.1 之后，这里同步 bump 到 "0.3.1"，并把 04 §3.4 与 plugin-guide 的版本串一起改。
const sdkModuleVersion = "0.3.1"

// defaultCaps 返回该 kind 的默认能力集（`loom plugin init` 生成模板的脚手架起点）。
// 这是**模板默认值**，不是宿主的能力枚举——插件作者可自由增删能力（ADR-041 元驱动）。
func defaultCaps(kind string) []string {
	switch kind {
	case "db":
		return []string{"db.query", "db.schema", "db.write"}
	case "mq":
		return []string{"mq.consume", "mq.publish"}
	case "file":
		return []string{"file.list", "file.open", "file.write", "file.delete"}
	}
	// 自定义 kind（ADR-043）：给一条自洽的示例能力 <kind>.<kind>，作者按需改名增删。
	return []string{kind + "." + kind}
}
