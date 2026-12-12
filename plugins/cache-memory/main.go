// Command loom-plugin-cache-memory 是内存缓存插件（首个非 db/mq/file 生态 kind）。
//
// 能力：cache.get / cache.set / cache.del。
//
// 本插件是 ADR-013「扩展只改插件」的**实证**：宿主对 cache 这个 kind 零语义——
// 它只是把 cache.get 的请求原样交给本插件、把结果装进信封。缓存后端是进程内
// map（免外部服务，全链路可离线验证），换 Redis/Memcached 只改本插件的
// Connect 与三条命令实现，宿主零改动。
//
// ADR-104 修订：**它不假装是一个可用的缓存**。loom 每次调用起一个插件进程
// （ADR-010），进程内 map 不跨调用存活，所以 `cache.set` / `cache.del` 一律
// 返回 SERVICE_NOT_AVAILABLE（exit 4），不再回 `ok:true` 让 agent 误以为写成功；
// `cache.get` 据此恒为 `found:false`（那确实是"这里什么都没有"的事实，
// 而不是"存过又丢了"）。要跨调用缓存，请换一个真实后端驱动。
//
// 权限语义：内存缓存无鉴权（单进程私有）；若换成 Redis 后端，ACL 由目标系统决定。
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

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "cache"
	driver     = "memory"
	version    = "0.1.3"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）
)

type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"`
	// ADR-043：写路径与声明式边界由插件自述（宿主只做机制）。
	WriteCapabilities []string        `json:"write_capabilities,omitempty"`
	Boundaries        []manifestBound `json:"boundaries,omitempty"`
}

// manifestBound 是 manifest 里的一条边界声明（ADR-043）；结构与宿主 registry.Boundary 对齐。
type manifestBound struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
}

// impl 是 cache 能力实现（通配实例 "*"，ADR-012）。
type impl struct {
	mu    sync.Mutex
	store map[string]any // 进程内 KV
}

func (i *impl) connFor() *impl { return i }

// Connect 是 cache 能力的连接前置。内存缓存无真实连接，此处仅做占位：
// 换 Redis 后端时，这里打开 redis.Client 并校验 Ping（与 db-redis 一致）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	return nil
}

// Invoke 按能力名分派（ADR-041：Handler 唯一能力入口）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	key, _ := params["key"].(string)
	switch capability {
	case "cache.get":
		if key == "" {
			return nil, types.E(types.ErrBadArgument, "empty key")
		}
		i.mu.Lock()
		defer i.mu.Unlock()
		// found:false 是事实（这里确实什么都没有），但**为什么**什么都没有必须一起说
		// （ADR-106）：这是进程内 map，每次调用都是新的进程，所以"上次存过"永远读不到。
		// 缺了这条 warning，agent 会以为"这台缓存是空的"，而不是"这个驱动跨调用不存在"。
		warn := []string{"cache:memory 是进程内演示驱动（ADR-013）：loom 一次调用一个插件进程，" +
			"本次看不到任何此前写入的值；跨调用缓存请换真实后端驱动"}
		v, ok := i.store[key]
		if !ok {
			return map[string]any{"found": false, "value": nil, "warnings": warn}, nil
		}
		return map[string]any{"found": true, "value": v, "warnings": warn}, nil
	case "cache.set":
		if key == "" {
			return nil, types.E(types.ErrBadArgument, "empty key")
		}
		// ADR-104（修订 ADR-091 决策 3）：**不再假装写入成功**。
		// 后端是进程内 map（ADR-013 的 kind 扩展实证件），loom 一次调用一个插件进程
		// （ADR-010），写进去的值随进程消失——`ok:true` 之后必然 miss，这就是一句谎。
		// 诚实做法只有两条：持久化，或明确说"不支持"。本驱动不回写磁盘（"memory"
		// 与行为必须一致），所以选后者：SERVICE_NOT_AVAILABLE（exit 4）。
		return nil, types.E(types.ErrServiceNotAvailable,
			"cache:memory is an in-process demo driver (ADR-013): loom starts one plugin process per call, "+
				"so a write cannot survive to the next call. cache.set is therefore unavailable here — "+
				"configure a real cache backend driver for cross-call caching.")
	case "cache.del":
		if key == "" {
			return nil, types.E(types.ErrBadArgument, "empty key")
		}
		// 同 cache.set：删除同样只在本次进程内有效，跨调用没有可删的东西。
		return nil, types.E(types.ErrServiceNotAvailable,
			"cache:memory is an in-process demo driver (ADR-013): cache.del has nothing to delete beyond "+
				"this call's process. Use a real cache backend driver for cross-call caching.")
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// Close 释放资源（内存缓存无外部资源）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		m := manifest{
			Kind:       kind,
			Driver:     driver,
			Version:    version,
			SDKVersion: sdkVersion,
			Capabilities: []string{
				"cache.get",
				"cache.set",
				"cache.del",
			},
			// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
			// ADR-104：本驱动不再提供可用的写入路径（cache.set / cache.del 一律
			// SERVICE_NOT_AVAILABLE），因此这里**不再声明** write_capabilities——
			// 声明了却永远不写，等于给审计面留一个假分类。
			ConfigSchemas: map[string]json.RawMessage{
				"cache.get": json.RawMessage(`{
					"type": "object",
					"required": ["key"],
					"properties": {
						"key": { "type": "string", "description": "缓存键" }
					},
					"additionalProperties": false
				}`),
				"cache.set": json.RawMessage(`{
					"type": "object",
					"required": ["key", "value"],
					"properties": {
						"key": { "type": "string", "description": "缓存键" },
						"value": { "type": "string", "description": "缓存值（字符串）" }
					},
					"additionalProperties": false
				}`),
				"cache.del": json.RawMessage(`{
					"type": "object",
					"required": ["key"],
					"properties": {
						"key": { "type": "string", "description": "缓存键" }
					},
					"additionalProperties": false
				}`),
			},
			OutputSchemas: map[string]json.RawMessage{
				"cache.get": json.RawMessage(`{
					"type": "object",
					"properties": {
						"found": { "type": "boolean" },
						"value": {}
					},
					"required": ["found", "value"]
				}`),
				"cache.set": json.RawMessage(`{
					"type": "object",
					"properties": { "ok": { "type": "boolean" } },
					"required": ["ok"]
				}`),
				"cache.del": json.RawMessage(`{
					"type": "object",
					"properties": { "deleted": { "type": "boolean" } },
					"required": ["deleted"]
				}`),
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
	}, map[string]any{
		"*": &impl{store: map[string]any{}},
	})
}
