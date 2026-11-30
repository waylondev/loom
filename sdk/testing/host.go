// Package testing 提供插件作者的单元测试用 mock host。
//
// 它让插件在**没有真实 loom 宿主**的情况下跑单测：把插件实现挂进来，
// 用与 sdk/plugin/serve.go 完全相同的类型断言分派逻辑（N13、ADR-012 通配实例），
// 直接调用 Handler 接口。测试断言的是"宿主视角下的行为"，而非进程边界——
// 进程边界/握手/信封由宿主自身的 M1 集成测试与验收脚本覆盖，插件作者无需复刻。
//
// ADR-041（元驱动）：能力从「每 kind 一组 map + 每能力一个方法」收敛为
// 「单一 Handler 注册表 + 通用 Invoke」。mock host 与之对齐，插件作者在测试里
// 用 h.Invoke(ctx, instanceID, capability, params) 驱动实现，断言返回的 JSON 值。
//
// 本包只被插件进程的测试链接（依赖 sdk/types，零 go-plugin 依赖），
// 宿主与生产代码不得 import（N3/agents.md §2.2）。
package testing

import (
	"context"

	"github.com/waylondev/loom/sdk/types"
)

// Host 是插件单测的 mock host：挂载实现、探测能力、调用接口。
//
// 与 sdk/plugin/serve.go 的 server 分派一致：
//   - 唯一实现接口是 types.Handler；
//   - 实例路由先精确匹配 instanceID，未命中回退通配键 "*"（ADR-012）。
type Host struct {
	handlers map[string]types.Handler
}

// New 构造 Host 并按类型断言注册实现（impls 是 instanceID -> impl 映射）。
//
// 支持通配键 "*"：单进程服务任意多实例的插件（如 db-file）只注册一个实现，
// 测试时用任意 instanceID 都能命中。与 sdk/plugin/serve.go 的 register 一致。
func New(impls map[string]any) *Host {
	h := &Host{handlers: map[string]types.Handler{}}
	for id, impl := range impls {
		if hh, ok := impl.(types.Handler); ok {
			h.handlers[id] = hh
		}
	}
	return h
}

// lookup 查 instance 实现：先精确匹配，未命中回退通配（ADR-012）。
func (h *Host) lookup(instanceID string) (types.Handler, bool) {
	if v, ok := h.handlers[instanceID]; ok {
		return v, true
	}
	if w, ok := h.handlers["*"]; ok {
		return w, true
	}
	return nil, false
}

// HasHandler 报告是否挂载了至少一个 Handler 实现。
func (h *Host) HasHandler() bool { return len(h.handlers) > 0 }

// Connect 建立 instance 连接（连接型能力前置）。
func (h *Host) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	impl, ok := h.lookup(instanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no impl for instance "+instanceID)
	}
	return impl.Connect(ctx, instanceID, cfg)
}

// Invoke 调用一个能力（未挂载 → UNKNOWN_INSTANCE；能力未实现由 impl 决定）。
func (h *Host) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	impl, ok := h.lookup(instanceID)
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no impl for instance "+instanceID)
	}
	return impl.Invoke(ctx, instanceID, capability, params)
}

// Close 关闭 instance（软清理）。
func (h *Host) Close(ctx context.Context, instanceID string) error {
	impl, ok := h.lookup(instanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no impl for instance "+instanceID)
	}
	return impl.Close(ctx, instanceID)
}
