// Command loom-plugin-echo 是测试专用插件（08 M1：打通链路 + golden + stdout 混沌）。
// 不属于正式 kind，不参与生态能力定义；仅用于宿主自检与 M1 验收。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "echo"
	driver     = "echo"
	version    = "0.1.0"
	sdkVersion = "0.2.0" // ADR-041：元驱动能力模型（Handler + 通用 Invoke）
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"` // ADR-041：能力 → draft-07 出参 schema
	// ADR-043：写路径与声明式边界由插件自述（宿主只做机制）。echo 两者皆无。
	WriteCapabilities []string        `json:"write_capabilities,omitempty"`
	Boundaries        []manifestBound `json:"boundaries,omitempty"`
	Guard             guard           `json:"guard"`
}

// manifestBound 是 manifest 里的一条边界声明（ADR-043）；结构与宿主 registry.Boundary 对齐。
type manifestBound struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
}

type guard struct {
	SQLParam string `json:"sql_param"`
}

// echoImpl 是 echo 能力实现（Handler 接口，ADR-041）。
type echoImpl struct{}

func (e *echoImpl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	return nil
}

func (e *echoImpl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if capability != "echo.echo" {
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
	message, _ := params["message"].(string)
	// M1 stdout 混沌测试：LOOM_ECHO_CHAOS=1 时在 RPC 处理期间向 stdout 写一行
	// 非 JSON 文本。go-plugin 已把 os.Stdout swap 成捕获管道（mux stdstream[0]），
	// 该行经 mux 流到宿主独立管道校验 → 非 `{` 开头 = 污染 → PLUGIN_CRASHED（ADR-006）。
	// 注意：不能用 os.NewFile(1,...) 直写 fd1——Windows 上句柄 1 无效，写入静默失败。
	if os.Getenv("LOOM_ECHO_CHAOS") == "1" {
		fmt.Println("NOT-A-JSON-LINE")
	}
	if message == "" {
		return nil, types.E(types.ErrBadArgument, "echo: empty message")
	}
	return map[string]any{"message": "echo: " + message}, nil
}

func (e *echoImpl) Close(ctx context.Context, instanceID string) error {
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		// validate：输出 manifest JSON（宿主 registry.ReadManifest 读取）
		m := manifest{
			Kind:       kind,
			Driver:     driver,
			Version:    version,
			SDKVersion: sdkVersion,
			Capabilities: []string{
				"echo.echo",
			},
			// ADR-016：echo 能力入参是 message（位置参数，非常规 flag）；draft-07
			// properties 声明 message 字符串契约（宿主 schema 合成透传）。
			ConfigSchemas: map[string]json.RawMessage{
				"echo.echo": json.RawMessage(`{
					"type": "object",
					"properties": {
						"message": { "type": "string", "description": "echo 位置参数消息" }
					},
					"additionalProperties": false
				}`),
			},
			OutputSchemas: map[string]json.RawMessage{
				"echo.echo": json.RawMessage(`{
					"type": "object",
					"properties": {
						"message": { "type": "string" }
					},
					"required": ["message"]
				}`),
			},
			Guard: guard{SQLParam: ""}, // echo 无 SQL 能力；留空合法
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
	}, map[string]any{
		// 通配挂载：echo 是无状态能力，任意 instance 名都应由同一实现服务。
		// 写成固定名（旧版为 "main"）会让任何 instance 名 ≠ 该字面量的调用
		// 直接报 UNKNOWN_INSTANCE: no impl for instance <name>。
		"*": &echoImpl{},
	})
}
