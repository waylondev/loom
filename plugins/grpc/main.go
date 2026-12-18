// 插件入口：manifest 自述（validate）+ spec 子命令 + go-plugin 服务端（ADR-041/047/128）。
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

// buildManifest 是 manifest 的唯一构造点（validate 与单测都读它，ADR-047）。
func buildManifest() manifest {
	return manifest{
		Kind:         kind,
		Driver:       driver,
		Version:      version,
		SDKVersion:   sdkVersion,
		Capabilities: []string{"grpc.call"},
		ConfigSchemas: map[string]json.RawMessage{
			"grpc.call": json.RawMessage(`{
  "type": "object",
  "properties": {
    "method": {"type": "string", "description": "一元方法，形如 pkg.Service/Method 或 pkg.Service.Method"},
    "request": {"type": "string", "description": "请求消息的 JSON（protojson 形态）；缺省即发空消息"},
    "metadata": {"type": "object", "description": "附加 gRPC metadata（小写字符串键值）"}
  },
  "required": ["method"],
  "additionalProperties": false
}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"grpc.call": grpcOutputSchema,
		},
		// gRPC 没有 HTTP 那样的读/写动词，审计分类保守取写（ADR-128）。
		WriteCapabilities: []string{"grpc.call"},
	}
}

func main() {
	// spec 子命令（ADR-128）：把服务反射/描述符集投影成能力声明。只输出数据。
	if len(os.Args) > 1 && os.Args[1] == "spec" {
		os.Exit(runSpec(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, _ := json.Marshal(buildManifest())
		fmt.Println(string(b))
		return
	}

	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: types.SDKVersion,
	}, map[string]any{
		// 通配挂载：gRPC 实例的连接状态都在 instance 结构里，任何实例名都由同一实现服务。
		"*": &impl{insts: map[string]*instance{}},
	})
}
