// Package client 是宿主侧持有的插件业务客户端封装（零 go-plugin 依赖）。
//
// 宿主 internal/runtime 用官方的 hashicorp/go-plugin 客户端（ADR-085）dispense 出
// 一个 *rpc.Client，本包把它包装成通用能力方法（与 sdk/plugin 接口对齐）。
//
// 服务名说明（关键）：go-plugin 服务端把 dispense 出的实现注册为
// "Plugin"（rpc_server.go serve()：RegisterName("Plugin", impl)），
// 因此调用形如 "Plugin.Invoke" / "Plugin.Connect" —— 不是 "loom.*"。
//
// ADR-041（元驱动）：客户端从「每能力一个强类型方法」收敛为「通用 Invoke」。
// 宿主命令面不再调用 cl.RPC().Query(...)/Write(...) 等 14 个方法，而是
// cl.RPC().Invoke(ctx, capability, params) —— 能力名与参数形状由 manifest 自述。
package client

import (
	"context"
	"errors"
	"net/rpc"
	"time"

	"github.com/waylondev/loom/sdk/types"
)

// Client 包装已 dispense 的 rpc.Client。
type Client struct {
	rpc  *rpc.Client
	name string // 服务名（固定 "Plugin"，与 go-plugin 服务端一致）
}

// NewClient 包装一个已与插件业务 RPC 连接好的 rpc.Client。
func NewClient(rc *rpc.Client) *Client {
	return &Client{rpc: rc, name: types.ServiceName}
}

// call 执行一次 RPC，支持 ctx 取消（宿主在 ctx 上挂 --timeout）。
//
// 取消链路（ADR-010 权威定义）：
//  1. 请求报文里的 DeadlineUnixNano 让插件侧 ctx 到期（**软取消**）；
//  2. 宿主 ctx 先到期（命令超时 / 信号打断）→ 宿主主动发 `Plugin.Cancel`
//     （软取消，仍不杀进程）；
//  3. 宽限期（2s）内插件仍未返回 → 返回超时错误，由调用方关闭进程连接
//     （硬取消，进程粒度）。
func (c *Client) call(ctx context.Context, method string, args, reply any) error {
	ch := make(chan error, 1)
	go func() {
		if err := types.DecodeWireError(c.rpc.Call(c.name+"."+method, args, reply)); err != nil {
			ch <- err
			return
		}
		// 解码后规整空切片：gob 会把它变回 nil，对 agent 就是 null（types.NormalizeJSON）
		types.NormalizeJSON(reply)
		ch <- nil
	}()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		// 软取消：请插件取消该 instance 的在途调用（不杀进程）
		var instanceID string
		if ar, ok := args.(interface{ GetInstanceID() string }); ok {
			instanceID = ar.GetInstanceID()
		}
		c.cancelSoft(instanceID)

		grace := time.NewTimer(cancelGrace)
		defer grace.Stop()
		select {
		case perr := <-ch:
			// 插件已按软取消返回：仍是"命令未完成"，按信号/超时语义归类。
			// 但如果插件确实回了错误，**保留它的原文**（ADR-106）：驱动给的那句
			// `Get "https://…": context deadline exceeded` 里带着"超的是哪个请求"，
			// 换成宿主的通用措辞就把这条线索抹掉了。码仍按 ctx 结局定——
			// "我方时钟到了"是宿主的事实，不该被插件自己的分类改写。
			if pe, ok := perr.(*types.PluginError); ok && pe != nil && pe.Message != "" {
				return types.E(cancelCode(ctx), pe.Message)
			}
			return types.E(cancelCode(ctx), "rpc call "+method+" cancelled (soft cancel honoured)")
		case <-grace.C:
			return types.E(cancelCode(ctx), "rpc call "+method+" timed out; plugin did not return in grace window")
		}
	}
}

// cancelGrace 是软取消的宽限期（ADR-010：默认 2s）。
const cancelGrace = 2 * time.Second

// cancelCode 区分"信号打断"（CANCELLED→exit 1）与"命令超时"（TIMEOUT→exit 6）。
func cancelCode(ctx context.Context) types.ErrorCode {
	if errors.Is(ctx.Err(), context.Canceled) {
		return types.ErrCancelled
	}
	return types.ErrTimeout
}

// cancelSoft 尽力请求插件取消 in-flight 调用（短超时，失败不影响主流程）。
func (c *Client) cancelSoft(instanceID string) {
	if instanceID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	done := make(chan struct{}, 1)
	go func() {
		req := types.InstanceRequest{InstanceID: instanceID}
		_ = c.rpc.Call(c.name+".Cancel", &req, &types.EmptyResult{})
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// ---- 协议级方法（连接 / 通用能力 / 关闭 / 握手） ----

// Connect 为 instance 建立连接句柄（连接型能力的前置）。
func (c *Client) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	req := types.ConnectReq{InstanceRequest: types.InstanceRequest{InstanceID: instanceID}, Config: cfg}
	return c.call(ctx, "Connect", &req, &types.EmptyResult{})
}

// InvokeOn 是通用能力调用（ADR-041 核心）：能力名 + map 入参 → 任意 JSON 结果。
//
// inst 携带 instance 路由键与 deadline；params 只承载能力自身入参（如 SQL、key、
// topic）。这保持「能力入参」与「路由协议」正交——instance 是协议，入参是能力。
func (c *Client) InvokeOn(ctx context.Context, inst types.InstanceRequest, capability string, params map[string]any) (any, error) {
	req := types.InvokeRequest{
		InstanceRequest: inst,
		Capability:      capability,
		Params:          params,
	}
	var out types.InvokeResult
	if err := c.call(ctx, "Invoke", &req, &out); err != nil {
		return nil, err
	}
	return out.Result, nil
}

// Close 释放 instance 句柄。
func (c *Client) Close(ctx context.Context, instanceID string) error {
	req := types.InstanceRequest{InstanceID: instanceID}
	return c.call(ctx, "Close", &req, &types.EmptyResult{})
}

// SdkVersion 读插件声明的 SDK 版本（04 §3.3 握手；宿主比对）。
func (c *Client) SdkVersion(ctx context.Context, out *string) error {
	return c.call(ctx, "SdkVersion", &struct{}{}, out)
}
