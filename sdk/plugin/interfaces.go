// Package plugin 提供插件作者构建插件所需的 SDK 面：go-plugin Serve 服务端、
// 能力接口（从 types 转发）、Meta 元数据。
//
// 本包**只被插件进程链接**（含 hashicorp/go-plugin 服务端）；
// 宿主（cmd/loom + internal/*）**禁止** import 本包（N3/agents.md §2.2），
// 否则会把 grpc/protobuf 编进宿主二进制。
//
// 能力接口的权威定义在 sdk/types（ADR-007 唯一类型源）；这里为兼容
// 插件作者的既有导入路径（sdk/plugin.DBQuery）做类型别名。
package plugin

import "github.com/loom-cli/loom-sdk/types"

// 能力接口（权威定义见 sdk/types；这里仅是转发别名，宿主侧用 sdk/client）。
type (
	// DBQuery 是 db 类插件的读接口（必实现）。
	DBQuery = types.DBQuery
	// DBWrite 是 db 类插件的写接口（可选）。
	DBWrite = types.DBWrite
	// MQConsume 是 mq 类插件的读接口（必实现）。
	MQConsume = types.MQConsume
	// MQPublish 是 mq 类插件的写接口（可选）。
	MQPublish = types.MQPublish
	// FileRead 是 file 类插件的读接口（必实现）。
	FileRead = types.FileRead
	// FileWrite 是 file 类插件的写接口（可选）。
	FileWrite = types.FileWrite
	// Echo 是测试专用实现接口（M1 golden；非生态 kind）。
	Echo = types.Echo
)
