// 线协议 RPC 请求/响应类型与握手常量（ADR-007：types 是唯一类型源）。
// 这些类型同时被宿主（sdk/client + internal/runtime）与插件（sdk/plugin/serve.go）
// 引用，并经过 net/rpc 默认 gob 编解码。禁止在别处复制定义。
package types

// ---- RPC 请求/响应（由 sdk/plugin/serve.go 的服务端方法使用） ----

// ConnectReq 携带 instance 路由键与连接配置（ADR-010）。
type ConnectReq struct {
	InstanceRequest
	Config ConnConfig `json:"config"`
}

// EchoReq 是 echo（测试专用 kind）请求。
type EchoReq struct {
	InstanceRequest
	Message string `json:"message"`
}

// EchoResp 是 echo 响应。
type EchoResp struct {
	Message string `json:"message"`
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
	// 因此宿主调用形如 "Plugin.Query" / "Plugin.Echo"。注意不是 "loom.*"。
	ServiceName = "Plugin"

	// EchoInstance 是测试专用 echo 插件的实例键（plugins/echo 固定注册 "main"）。
	// M1 链路验证用；非生态 kind，不参与实例路由语义。
	EchoInstance = "main"

	// SDKVersion 是 loom-sdk 的当前版本（04 §3.3 握手校验基准）。
	// 插件在 meta.SDKVersion 声明其构建所用 SDK 版本；宿主在 SdkVersion RPC
	// 握手时比对：不兼容 → SDK_VERSION_MISMATCH（退出码 4）。
	// 0.x 要求完全相等；1.x 起按 semver MAJOR 内兼容。
	SDKVersion = "0.1.0"
)
