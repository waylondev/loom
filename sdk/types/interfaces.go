// 能力实现接口（ADR-041 元驱动能力模型权威）。
//
// 元驱动下，插件作者不再为每个能力实现独立的强类型接口（DBQuery/FileRead/…），
// 而是实现**唯一的 Handler 接口**：按 capability 字符串分派 + map 入参。
// 能力签名（入参/出参 schema）由插件 manifest 自述，宿主/SDK 只做通用转发。
//
// 这些接口放在 types（零依赖、宿主与插件共享的唯一类型源）：
//   - 宿主侧 sdk/client 用 Handler 做编译期断言；
//   - 插件侧 sdk/plugin 用 Handler 做注册期类型断言（N13 二进制二分）。
package types

import "context"

// Handler 是插件的能力实现接口（唯一；元驱动能力模型，ADR-041）。
//
// 与旧模型（每 kind 一个接口、每能力一个方法）不同，Handler 只有两个能力相关
// 方法：Connect（连接前置）与 Invoke（通用能力分派）。能力从「编译期方法」变为
// 「运行期字符串分派」——新增能力只需插件在 manifest 声明 + 在 Invoke 里加一个
// case，宿主/SDK 零改动。
type Handler interface {
	// Connect 为 instance 建立连接句柄（db/mq/file/cache 各自的连接语义不同，
	// 但都是「为该 instance 准备好一个可用句柄」）。无连接语义的插件（如纯内存）
	// 返回 nil 即可。
	Connect(ctx context.Context, instanceID string, cfg ConnConfig) error

	// Invoke 分派一个能力调用。instanceID 是路由键（哪个实例），capability 是
	// 能力名（如 "db.query"），params 是入参（键名与 manifest 入参 schema 一致），
	// 返回任意 JSON 友好值。未实现该能力 → 返回 ErrServiceNotAvailable。
	Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error)

	// Close 释放 instance 的连接句柄（软清理；进程退出时兜底回收）。
	Close(ctx context.Context, instanceID string) error
}
