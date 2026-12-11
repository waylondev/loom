// 线协议 RPC 请求/响应类型与握手常量（ADR-007：types 是唯一类型源）。
// 这些类型同时被宿主（sdk/client + internal/runtime）与插件（sdk/plugin/serve.go）
// 引用，并经过 net/rpc 默认 gob 编解码。禁止在别处复制定义。
package types

// ---- RPC 请求/响应（由 sdk/plugin/serve.go 的服务端方法使用） ----

// ConnectReq 携带 instance 路由键与连接配置（ADR-010）。
// 连接是**协议级**操作（一切连接型能力的前置），故保留独立 RPC，
// 而非并入通用 Invoke。
type ConnectReq struct {
	InstanceRequest
	Config ConnConfig `json:"config"`
}

// ---- 握手常量（go-plugin 协议 + SDK 版本；宿主与插件必须一致） ----

const (
	// ProtocolVersion 是 go-plugin HandshakeConfig.ProtocolVersion。
	// 宿主与插件协商的 api 协议版本（协议行第 2 段）。
	ProtocolVersion = 1

	// MagicCookieKey/Value 是 go-plugin 魔法 cookie（协议行前置校验）。
	// 宿主以环境变量形式注入插件进程；值必须与 sdk/plugin.Handshake 完全一致。
	MagicCookieKey   = "LOOM_AGENT_PLUGIN"
	MagicCookieValue = "loom-plugin-1"

	// CoreProtocolVersion 是 go-plugin 核心协议版本（协议行第 1 段）。
	CoreProtocolVersion = 1

	// PluginName 是 go-plugin PluginSet 里本 SDK 插件的名字（Dispense 键）。
	PluginName = "loom"

	// ServiceName 是业务 RPC 服务名。go-plugin 服务端把 dispense 出的实现
	// 注册为 "Plugin"（rpc_server.go serve()：RegisterName("Plugin", impl)），
	// 因此宿主调用形如 "Plugin.Invoke" / "Plugin.Connect"。注意不是 "loom.*"。
	ServiceName = "Plugin"

	// SDKVersion 是 loom-sdk 的当前版本（04 §3.3 握手校验基准）。
	// 插件在 meta.SDKVersion 声明其构建所用 SDK 版本；宿主在 SdkVersion RPC
	// 握手时比对：不兼容 → SDK_VERSION_MISMATCH（退出码 4）。
	// 0.x 要求完全相等；1.x 起按 semver MAJOR 内兼容。
	//
	// ADR-041（元驱动）是本 SDK 的一次**协议跃迁**：能力从强类型 RPC 收敛为
	// 通用 Invoke + map 入参。故 bump 到 0.2.0，旧插件（0.1.x）在握手时即被
	// 宿主拒绝（SDK_VERSION_MISMATCH），不做跨版本兼容迁移。
	// ADR-101：错误改为 JSON 线编码（旧前缀形态解析不了冒号 message）。
	// 旧宿主会把 JSON 当 message 文本吞掉、code 退化为 GENERIC —— 故 bump
	// 到 0.3.0，让"装了旧包"在 install / 握手这一步就明确报 SDK_VERSION_MISMATCH。
	SDKVersion = "0.3.0"
)
