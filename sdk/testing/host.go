// Package testing 提供插件作者的单元测试用 mock host。
//
// 它让插件在**没有真实 loom 宿主**的情况下跑单测：把插件实现挂进来，
// 用与 sdk/plugin/serve.go 完全相同的类型断言分派逻辑（N13 读/写二分、
// ADR-012 通配实例），直接调用能力接口。测试断言的是"宿主视角下的行为"，
// 而非进程边界——进程边界/握手/信封由宿主自身的 M1 集成测试与验收脚本覆盖，
// 插件作者无需在本包复刻。
//
// 本包只被插件进程的测试链接（依赖 sdk/types，零 go-plugin 依赖），
// 宿主与生产代码不得 import（N3/agents.md §2.2）。
package testing

import (
	"context"

	"github.com/loom-cli/loom-sdk/types"
)

// Host 是插件单测的 mock host：挂载实现、探测能力、调用接口。
//
// 与 sdk/plugin/serve.go 的 server 分派一致：
//   - 读接口必实现；写接口独立可选，未实现则相应调用返回 SERVICE_NOT_AVAILABLE；
//   - 实例路由先精确匹配 instanceID，未命中回退通配键 "*"（ADR-012）。
type Host struct {
	db   map[string]types.DBQuery
	dbw  map[string]types.DBWrite
	mq   map[string]types.MQConsume
	mqp  map[string]types.MQPublish
	file map[string]types.FileRead
	fw   map[string]types.FileWrite
	echo map[string]types.Echo
}

// New 构造 Host 并按类型断言注册实现（impls 是 instanceID -> impl 映射）。
//
// 支持通配键 "*"：单进程服务任意多实例的插件（如 db-file）只注册一个实现，
// 测试时用任意 instanceID 都能命中。与 sdk/plugin/serve.go 的 register 一致。
func New(impls map[string]any) *Host {
	h := &Host{
		db:   map[string]types.DBQuery{},
		dbw:  map[string]types.DBWrite{},
		mq:   map[string]types.MQConsume{},
		mqp:  map[string]types.MQPublish{},
		file: map[string]types.FileRead{},
		fw:   map[string]types.FileWrite{},
		echo: map[string]types.Echo{},
	}
	for id, impl := range impls {
		h.register(id, impl)
	}
	return h
}

// register 用类型断言把 impl 挂到能力集（与 sdk/plugin/serve.go 的 register 一致，N13）。
func (h *Host) register(id string, impl any) {
	switch v := impl.(type) {
	case types.DBQuery:
		h.db[id] = v
		if w, ok := impl.(types.DBWrite); ok {
			h.dbw[id] = w
		}
	case types.MQConsume:
		h.mq[id] = v
		if w, ok := impl.(types.MQPublish); ok {
			h.mqp[id] = w
		}
	case types.FileRead:
		h.file[id] = v
		if w, ok := impl.(types.FileWrite); ok {
			h.fw[id] = w
		}
	case types.Echo:
		h.echo[id] = v
	}
}

// lookup 查 instance 实现：先精确匹配，未命中回退通配（ADR-012）。
func lookup[T any](m map[string]T, instanceID string) (T, bool) {
	if v, ok := m[instanceID]; ok {
		return v, true
	}
	if w, ok := m["*"]; ok {
		return w, true
	}
	var zero T
	return zero, false
}

// ---- 能力探测（宿主视角的 N13 二分：读了 manifest 就知道装配哪些服务） ----

// HasDBQuery 报告是否挂载了 db 读接口。
func (h *Host) HasDBQuery() bool { return len(h.db) > 0 }

// HasDBWrite 报告是否挂载了 db 写接口。
func (h *Host) HasDBWrite() bool { return len(h.dbw) > 0 }

// HasMQConsume 报告是否挂载了 mq 读接口。
func (h *Host) HasMQConsume() bool { return len(h.mq) > 0 }

// HasMQPublish 报告是否挂载了 mq 写接口。
func (h *Host) HasMQPublish() bool { return len(h.mqp) > 0 }

// HasFileRead 报告是否挂载了 file 读接口。
func (h *Host) HasFileRead() bool { return len(h.file) > 0 }

// HasFileWrite 报告是否挂载了 file 写接口。
func (h *Host) HasFileWrite() bool { return len(h.fw) > 0 }

// ---- 能力调用（返回原始结果与错误，与真实 RPC 一致） ----

// Connect 建立 instance 连接（db/mq/file 共用；echo 无连接语义，返回 nil）。
func (h *Host) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if d, ok := lookup(h.db, instanceID); ok {
		return d.Connect(ctx, instanceID, cfg)
	}
	if c, ok := lookup(h.mq, instanceID); ok {
		return c.Connect(ctx, instanceID, cfg)
	}
	if f, ok := lookup(h.file, instanceID); ok {
		return f.Connect(ctx, instanceID, cfg)
	}
	return types.E(types.ErrUnknownInstance, "no impl for instance "+instanceID)
}

// Query 调用 db.query（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	d, ok := lookup(h.db, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "db.query not implemented")
	}
	return d.Query(ctx, req)
}

// Schema 调用 db.schema（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	d, ok := lookup(h.db, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "db.schema not implemented")
	}
	return d.Schema(ctx, req)
}

// Write 调用 db.write（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	w, ok := lookup(h.dbw, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "db.write not implemented")
	}
	return w.Write(ctx, req)
}

// Consume 调用 mq.consume（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	c, ok := lookup(h.mq, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "mq.consume not implemented")
	}
	return c.Consume(ctx, req)
}

// Publish 调用 mq.publish（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	p, ok := lookup(h.mqp, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "mq.publish not implemented")
	}
	return p.Publish(ctx, req)
}

// List 调用 file.list（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) List(ctx context.Context, req types.ListRequest) (*types.ListResult, error) {
	f, ok := lookup(h.file, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "file.list not implemented")
	}
	return f.List(ctx, req)
}

// Open 调用 file.open（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error) {
	f, ok := lookup(h.file, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "file.open not implemented")
	}
	return f.Open(ctx, req)
}

// FileWrite 调用 file.write（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) FileWrite(ctx context.Context, req types.FileWriteRequest) (*types.WriteResult, error) {
	w, ok := lookup(h.fw, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "file.write not implemented")
	}
	return w.Write(ctx, req)
}

// Delete 调用 file.delete（未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Delete(ctx context.Context, req types.DeleteRequest) (*types.EmptyResult, error) {
	w, ok := lookup(h.fw, req.InstanceID)
	if !ok {
		return nil, types.E(types.ErrServiceNotAvailable, "file.delete not implemented")
	}
	return w.Delete(ctx, req)
}

// Echo 调用 echo.echo（测试专用 kind；未实现 → SERVICE_NOT_AVAILABLE）。
func (h *Host) Echo(ctx context.Context, instanceID, message string) (string, error) {
	e, ok := lookup(h.echo, instanceID)
	if !ok {
		return "", types.E(types.ErrServiceNotAvailable, "echo.echo not implemented")
	}
	return e.Echo(ctx, message)
}

// Close 关闭 instance（三种 kind 共用；echo 无连接语义，返回 nil）。
func (h *Host) Close(ctx context.Context, instanceID string) error {
	if d, ok := lookup(h.db, instanceID); ok {
		return d.Close(ctx, instanceID)
	}
	if c, ok := lookup(h.mq, instanceID); ok {
		return c.Close(ctx, instanceID)
	}
	if f, ok := lookup(h.file, instanceID); ok {
		return f.Close(ctx, instanceID)
	}
	return types.E(types.ErrUnknownInstance, "no impl for instance "+instanceID)
}
