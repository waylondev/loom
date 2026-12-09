// loom-sdk 外部依赖示例：一个**不在 loom 仓库内**的插件长什么样。
//
// 本目录是一个独立的 Go module（有自己的 go.mod），只依赖 `github.com/waylondev/loom/sdk`，
// 宿主 internal/* 一概不可见。它给 loom 增加一个全新 kind `sys:env`，宿主改动 0 行。
//
// 跑通三步：
//
//	cd examples/sdk-plugin
//	go build -o loom-plugin-sys-env .
//	# 把二进制放进 $LOOM_HOME/plugins/，config 里加：hostenv: {plugin: "sys:env"}
//	loom sys info --instance hostenv
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "sys"
	driver     = "env"
	version    = "0.1.0"
	sdkVersion = types.SDKVersion
)

// manifest 与宿主 registry.Manifest 的 json 标签一致（04 §3）；最小可用字段即可。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"`
}

type envImpl struct{}

func (e *envImpl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	return nil
}

func (e *envImpl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if capability != "sys.info" {
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
	host, _ := os.Hostname()
	return map[string]any{
		"hostname": host,
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"pid":      os.Getpid(),
		"env_keys": len(os.Environ()),
	}, nil
}

func (e *envImpl) Close(ctx context.Context, instanceID string) error { return nil }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		m := manifest{
			Kind:         kind,
			Driver:       driver,
			Version:      version,
			SDKVersion:   sdkVersion,
			Capabilities: []string{"sys.info"},
			ConfigSchemas: map[string]json.RawMessage{
				"sys.info": json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			},
			OutputSchemas: map[string]json.RawMessage{
				"sys.info": json.RawMessage(`{"type":"object","properties":{"hostname":{"type":"string"},"os":{"type":"string"},"arch":{"type":"string"},"pid":{"type":"integer"},"env_keys":{"type":"integer"}},"required":["hostname","os","arch"]}`),
			},
		}
		b, _ := json.Marshal(m)
		fmt.Println(string(b))
		return
	}

	// 通配挂载：任意 instance 名都由同一份实现服务，避免 "no impl for instance"。
	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{"*": &envImpl{}})
}
