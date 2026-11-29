package cli

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlMarshal 序列化 pluginYAML（缩进 2，与 yaml.v3 默认一致）。
func yamlMarshal(p pluginYAML) ([]byte, error) {
	return yaml.Marshal(p)
}

// goModTemplate 生成骨架 go.mod（module + require loom-sdk + replace 占位）。
//
// replace 用环境变量 LOOM_SDK_PATH 或相对路径占位；作者在 loom 仓库内开发时
// 用 go.work 自动解析，无需 replace；独立开发时把 <LOOM_SDK_PATH> 换成 sdk 目录。
func goModTemplate(kind, driver string) string {
	return fmt.Sprintf(`module github.com/loom-cli/loom-plugin-%s-%s

go 1.26.4

require github.com/loom-cli/loom-sdk v0.0.0

// SDK 的对外版本在 manifest 的 sdkVersion 字段（%s）里声明；go.mod 的版本号
// 只是占位（Go 版本必须是 vX.Y.Z 形式，0.2.0 会被 go 解析器拒绝）。
// 独立开发时取消注释，指向本机 loom-sdk 目录（在 loom 仓库内用 go.work 可省略）：
// replace github.com/loom-cli/loom-sdk => /path/to/loom/sdk
`, kind, driver, sdkVersionConst())
}

// mainGoTemplate 生成骨架 main.go（mock 后端；作者替换为真实驱动）。
func mainGoTemplate(kind, driver string) string {
	return fmt.Sprintf(`// Command loom-plugin-%[1]s-%[2]s 是 %[1]s 类插件骨架（loom plugin init 生成）。
//
// 当前为 mock 后端（内存存储），仅用于打通 init → build → install → schema 链路；
// 把 impl 里的 mock 逻辑替换为真实驱动（官方/事实标准客户端，04 §10），
// 并在 Connect 里用 cfg.DSN / cfg.Params 建立连接即可。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "%[1]s"
	driver     = "%[2]s"
	version    = "0.1.0"
	sdkVersion = %[6]q
)

// manifest 与宿主 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `+"`json:\"kind\"`"+`
	Driver        string                     `+"`json:\"driver\"`"+`
	Version       string                     `+"`json:\"version\"`"+`
	SDKVersion    string                     `+"`json:\"sdk_version\"`"+`
	Capabilities  []string                   `+"`json:\"capabilities\"`"+`
	ConfigSchemas map[string]json.RawMessage `+"`json:\"config_schemas,omitempty\"`"+`
	// ADR-043：出参契约、写路径、声明式边界都由插件自述（宿主只做机制）。
	OutputSchemas     map[string]json.RawMessage `+"`json:\"output_schemas,omitempty\"`"+`
	WriteCapabilities []string                   `+"`json:\"write_capabilities,omitempty\"`"+`
	Boundaries        []manifestBound            `+"`json:\"boundaries,omitempty\"`"+`
}

// manifestBound 是一条声明式边界（ADR-043）：Param 是入参名，Source 目前只支持
// "root"（取 instance 的 root）。宿主据此做 pathroot 归一化与越界判定。
type manifestBound struct {
	Capability string `+"`json:\"capability,omitempty\"`"+`
	Param      string `+"`json:\"param\"`"+`
	Source     string `+"`json:\"source\"`"+`
}

// impl 是 %[1]s 能力实现（通配实例 "*"：单进程服务任意多实例，ADR-012）。
type impl struct {
	mu   sync.Mutex
	conn map[string]bool // instanceID -> 已连接
}

func newImpl() *impl { return &impl{conn: map[string]bool{}} }

// Connect 建立 per-instance 连接（mock：仅记录；真实插件在此用 cfg.DSN/Params 建连）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" {
		return types.E(types.ErrBadArgument, "dsn 必须提供")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.conn[instanceID] = true
	return nil
}

func (i *impl) connected(instanceID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.conn[instanceID]
}

func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.conn, instanceID)
	return nil
}

%[3]s

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		m := manifest{
			Kind:       kind,
			Driver:     driver,
			Version:    version,
			SDKVersion: sdkVersion,
			Capabilities: []string{
				%[4]s
			},
			ConfigSchemas: map[string]json.RawMessage{
				%[5]s
			},
		}
		b, _ := json.Marshal(m)
		fmt.Println(string(b))
		return
	}
	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{"*": newImpl()})
}
`, kind, driver, methodImpls(kind), capabilityList(kind), schemaList(kind), sdkVersionConst())
}

// methodImpls 按 kind 返回实现方法体。
func methodImpls(kind string) string {
	switch kind {
	case "db":
		return `// Invoke 分派能力（SDK 的 Handler 只有 Invoke：能力名 + params，ADR-041）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if !i.connected(instanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	switch capability {
	case "db.query":
		return map[string]any{"columns": []string{"x"}, "rows": [][]any{{1}}, "row_count": 1}, nil
	case "db.schema":
		return map[string]any{"tables": []any{}}, nil
	case "db.write":
		return map[string]any{"affected": 0}, nil
	}
	return nil, types.E(types.ErrServiceNotAvailable, "capability not implemented: "+capability)
}`
	case "mq":
		return `// Invoke 分派能力（SDK 的 Handler 只有 Invoke：能力名 + params，ADR-041）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if !i.connected(instanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	switch capability {
	case "mq.consume":
		return map[string]any{"messages": []any{}, "next_offset": -1}, nil
	case "mq.publish":
		return map[string]any{}, nil
	}
	return nil, types.E(types.ErrServiceNotAvailable, "capability not implemented: "+capability)
}`
	case "file":
		return `// Invoke 分派能力（SDK 的 Handler 只有 Invoke：能力名 + params，ADR-041）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if !i.connected(instanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	switch capability {
	case "file.list":
		return map[string]any{"entries": []any{}}, nil
	case "file.open":
		return map[string]any{"data": "", "offset": params["offset"]}, nil
	case "file.write":
		return map[string]any{"affected": 0}, nil
	case "file.delete":
		return map[string]any{"deleted": true}, nil
	}
	return nil, types.E(types.ErrServiceNotAvailable, "capability not implemented: "+capability)
}`
	}
	// 未知 kind（ADR-043「一切皆插件」）：生成通用 Invoke 骨架。宿主不认 kind 的
	// 任何语义，能力名与入参全部由 manifest 自述，所以任何 kind 都能从同一骨架开始。
	return `// Invoke 是通用能力入口（mock：原样回显 capability/params）。
// 自定义 kind 的全部能力在此分发：switch capability { case "<kind>.<name>": ... }。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if !i.connected(instanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return map[string]any{"capability": capability, "params": params}, nil
}`
}

// capabilityList 生成 capabilities 数组元素（带引号，每个元素后都带逗号——
// Go slice literal 允许 trailing comma，避免"末行缺逗号"编译错）。
func capabilityList(kind string) string {
	parts := make([]string, 0, len(defaultCaps(kind)))
	for _, c := range defaultCaps(kind) {
		parts = append(parts, fmt.Sprintf("%q", c))
	}
	// 末尾也加逗号（trailing comma 合法），保证换行分隔时每个元素后都有逗号
	return strings.Join(parts, ",\n\t\t\t\t") + ","
}

// schemaList 生成 config_schemas map 元素（最小：读能力声明一个 sql/topic/path 入参）。
// 末尾带逗号（Go map literal trailing comma 合法），保证换行分隔时语法正确。
func schemaList(kind string) string {
	switch kind {
	case "db":
		return `"db.query": json.RawMessage(` + "`" + `{"type":"object","required":["sql"],"properties":{"sql":{"type":"string"}}}` + "`" + `),`
	case "mq":
		return `"mq.consume": json.RawMessage(` + "`" + `{"type":"object","required":["topic"],"properties":{"topic":{"type":"string"}}}` + "`" + `),`
	case "file":
		return `"file.open": json.RawMessage(` + "`" + `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}` + "`" + `),`
	}
	// 自定义 kind（ADR-043）：给示例能力一个开放入参 schema，作者按真实语义收紧。
	c := kind + "." + kind
	return `"` + c + `": json.RawMessage(` + "`" + `{"type":"object","properties":{}}` + "`" + `),`
}

// mainTestTemplate 生成骨架 main_test.go：用 sdk/testing 的 mock host 跑单测，
// 让插件**无需真实 loom 宿主**即可验证调用链路（M4 验收点）。
//
// SDK 的 Handler 只有一个入口 Invoke（ADR-041：能力名 + params），所以断言对
// 所有 kind 同形——不按 kind 分支，自定义 kind 与内置 kind 一致。
func mainTestTemplate(kind, driver string) string {
	first := kind + "." + kind
	if caps := defaultCaps(kind); len(caps) > 0 {
		first = caps[0]
	}
	return fmt.Sprintf(`package main

import (
	"context"
	"testing"

	loomtest "github.com/loom-cli/loom-sdk/testing"
	"github.com/loom-cli/loom-sdk/types"
)

// TestHostInvoke 用 sdk/testing 的 mock host 走宿主视角的调用序列：
// 挂载实现 → Connect → Invoke 一个能力 → Close。无需启动真实 loom。
func TestHostInvoke(t *testing.T) {
	h := loomtest.New(map[string]any{"*": newImpl()})
	ctx := context.Background()

	if !h.HasHandler() {
		t.Fatal("expected handler mounted")
	}
	if err := h.Connect(ctx, "demo", types.ConnConfig{DSN: "mock://local"}); err != nil {
		t.Fatalf("Connect: %%v", err)
	}
	if _, err := h.Invoke(ctx, "demo", %q, map[string]any{}); err != nil {
		t.Fatalf("Invoke: %%v", err)
	}
	if err := h.Close(ctx, "demo"); err != nil {
		t.Fatalf("Close: %%v", err)
	}
}
`, first)
}

// pluginExampleYAML 生成 plugin.example.yaml：展示 capabilities 的 config_schemas
// 编写示例（供作者参考；不影响 build/install）。
func pluginExampleYAML(kind, driver string) string {
	return fmt.Sprintf(`# plugin.yaml 完整示例（04 §3.7）。init 生成的 plugin.yaml 已可用；
# 本文件仅展示 capabilities 与 config_schemas 的完整写法供参考。
apiVersion: v1
kind: %[1]s
driver: %[2]s
binary: loom-plugin-%[1]s-%[2]s
version: 0.1.0
sdkVersion: 0.1.0
description: TODO
capabilities:
%[3]s
`, kind, driver, capListYAML(defaultCaps(kind)))
}

// capListYAML 生成 YAML 列表缩进。
func capListYAML(caps []string) string {
	var b strings.Builder
	for _, c := range caps {
		b.WriteString("  - " + c + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
