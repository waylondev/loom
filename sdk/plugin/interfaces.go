// Package plugin 提供插件作者构建插件所需的 SDK 面：go-plugin Serve 服务端、
// 能力接口（从 types 转发）、Meta 元数据。
//
// 本包**只被插件进程链接**（含 hashicorp/go-plugin 服务端）；
// 宿主（cmd/loom + internal/*）**禁止** import 本包（N3/agents.md §2.2），
// 否则会把 grpc/protobuf 编进宿主二进制。
//
// 能力接口的权威定义在 sdk/types（ADR-007 唯一类型源）；这里为兼容
// 插件作者的既有导入路径（sdk/plugin.Handler）做类型别名。
//
// ADR-041（元驱动）：能力接口从「每 kind 一个」收敛为「唯一 Handler」。
package plugin

import "github.com/waylondev/loom/sdk/types"

// 能力接口（权威定义见 sdk/types；这里仅是转发别名，宿主侧用 sdk/client）。
type (
	// Handler 是插件的能力实现接口（唯一；元驱动能力模型，ADR-041）。
	Handler = types.Handler
)
