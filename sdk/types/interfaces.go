// 读/写能力接口（N13/H4，04 §4 权威）。
//
// 读接口必实现；写接口是独立可选接口，SDK 用类型断言探测。
// 不存在的"可选方法"——独立接口才是 Go 的正确表达。
//
// 这些接口放在 types（零依赖、宿主与插件共享的唯一类型源）：
//   - 宿主侧 sdk/client 用它们做编译期断言（client 实现全部能力接口）；
//   - 插件侧 sdk/plugin 用它们做注册期类型断言（N13 二进制二分）。
package types

import "context"

// DBQuery 是 db 类插件的读接口（必实现）。
type DBQuery interface {
	Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
	Query(ctx context.Context, req QueryRequest) (*QueryResult, error)
	Schema(ctx context.Context, req SchemaRequest) (*SchemaResult, error)
	Close(ctx context.Context, instanceID string) error
}

// DBWrite 是 db 类插件的写接口（可选）。
type DBWrite interface {
	Write(ctx context.Context, req WriteRequest) (*WriteResult, error)
}

// MQConsume 是 mq 类插件的读接口（必实现）。
type MQConsume interface {
	Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
	Consume(ctx context.Context, req ConsumeRequest) (*ConsumeResult, error)
	Close(ctx context.Context, instanceID string) error
}

// MQPublish 是 mq 类插件的写接口（可选）。
type MQPublish interface {
	Publish(ctx context.Context, req PublishRequest) (*PublishResult, error)
}

// FileRead 是 file 类插件的读接口（必实现）。
type FileRead interface {
	Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
	List(ctx context.Context, req ListRequest) (*ListResult, error)
	Open(ctx context.Context, req OpenRequest) (*ReadResult, error)
	Close(ctx context.Context, instanceID string) error
}

// FileWrite 是 file 类插件的写接口（可选）。
type FileWrite interface {
	Write(ctx context.Context, req FileWriteRequest) (*WriteResult, error)
	Delete(ctx context.Context, req DeleteRequest) (*EmptyResult, error)
}

// Echo 是测试专用实现接口（M1 golden；非生态 kind）。
type Echo interface {
	Echo(ctx context.Context, message string) (string, error)
}
