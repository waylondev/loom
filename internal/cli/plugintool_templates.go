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

require github.com/loom-cli/loom-sdk %s

// 独立开发时取消注释，指向本机 loom-sdk 目录（go.work 场景可省略）：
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
		return `// Query 返回结果集（mock：固定返回一行）。
func (i *impl) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.QueryResult{Columns: []string{"x"}, Rows: [][]any{{1}}, RowCount: 1}, nil
}

// Schema 返回表/视图清单 + 列定义（mock：空表；真实插件取自省元数据，ADR-036）。
func (i *impl) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.SchemaResult{Tables: []types.Table{}}, nil
}

// Write 执行写语句（mock：返回 affected=0；真实插件取目标系统真实变更行数）。
func (i *impl) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.WriteResult{Affected: 0}, nil
}`
	case "mq":
		return `// Consume 一次性有界消费（mock：返回空批；位置由入参决定，ADR-035）。
func (i *impl) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.ConsumeResult{Messages: []types.Msg{}, NextOffset: -1}, nil
}

// Publish 发布一条消息（mock：返回 0）。
func (i *impl) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.PublishResult{}, nil
}`
	case "file":
		return `// List 列出目录（mock：空；真实插件走三方客户端）。
func (i *impl) List(ctx context.Context, req types.ListRequest) (*types.ListResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.ListResult{Entries: []types.Entry{}}, nil
}

// Open 从 Offset 起读一块（mock：空；真实插件把 offset 交给三方库定位，ADR-033）。
func (i *impl) Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.ReadResult{Data: []byte{}, Offset: req.Offset}, nil
}

// Write 写文件（mock：返回 affected=0）。
func (i *impl) Write(ctx context.Context, req types.FileWriteRequest) (*types.WriteResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.WriteResult{Affected: 0}, nil
}

// Delete 删除文件（mock：返回 deleted=true；失败走 error）。
func (i *impl) Delete(ctx context.Context, req types.DeleteRequest) (*types.EmptyResult, error) {
	if !i.connected(req.InstanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+req.InstanceID)
	}
	return &types.EmptyResult{}, nil
}`
	}
	return ""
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
	return ""
}

// mainTestTemplate 生成骨架 main_test.go：用 sdk/testing 的 mock host 跑单测，
// 让插件**无需真实 loom 宿主**即可验证接口行为（M4 验收点）。
func mainTestTemplate(kind, driver string) string {
	return fmt.Sprintf(`package main

import (
	"context"
	"testing"

	loomtest "github.com/loom-cli/loom-sdk/testing"
	"github.com/loom-cli/loom-sdk/types"
)

// TestHostConnectQuery 用 sdk/testing 的 mock host 走宿主视角的调用序列：
// 挂载实现 → Connect → 能力调用。无需启动真实 loom。
func TestHostConnectQuery(t *testing.T) {
	h := loomtest.New(map[string]any{"*": newImpl()})
	ctx := context.Background()

	if !h.HasDBQuery() && !h.HasMQConsume() && !h.HasFileRead() {
		t.Fatal("expected read interface mounted")
	}
	if err := h.Connect(ctx, "demo", types.ConnConfig{DSN: "mock://local"}); err != nil {
		t.Fatalf("Connect: %%v", err)
	}
	if err := h.Close(ctx, "demo"); err != nil {
		t.Fatalf("Close: %%v", err)
	}
}
`)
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
