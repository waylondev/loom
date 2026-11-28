// Package client 是宿主侧持有的插件业务客户端封装（零 go-plugin 依赖）。
//
// 宿主 internal/runtime 用自研 yamux+net/rpc 握手拿到 dispense 出的
// *rpc.Client，本包把它包装成 04 §4 的全部能力方法（与 sdk/plugin 接口对齐）。
//
// 服务名说明（关键）：go-plugin 服务端把 dispense 出的实现注册为
// "Plugin"（rpc_server.go serve()：RegisterName("Plugin", impl)），
// 因此调用形如 "Plugin.Query" / "Plugin.Echo" —— 不是 "loom.*"。
package client

import (
	"context"
	"errors"
	"net/rpc"
	"time"

	"github.com/loom-cli/loom-sdk/types"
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
		case <-ch:
			// 插件已按软取消返回：仍是"命令未完成"，按信号/超时语义归类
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

// ---- DB 能力 ----

func (c *Client) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	req := types.ConnectReq{InstanceRequest: types.InstanceRequest{InstanceID: instanceID}, Config: cfg}
	return c.call(ctx, "Connect", &req, &types.EmptyResult{})
}

func (c *Client) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	var out types.QueryResult
	if err := c.call(ctx, "Query", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	var out types.SchemaResult
	if err := c.call(ctx, "Schema", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	var out types.WriteResult
	if err := c.call(ctx, "Write", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Close(ctx context.Context, instanceID string) error {
	req := types.InstanceRequest{InstanceID: instanceID}
	return c.call(ctx, "Close", &req, &types.EmptyResult{})
}

// ---- MQ 能力 ----

func (c *Client) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	var out types.ConsumeResult
	if err := c.call(ctx, "Consume", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	var out types.PublishResult
	if err := c.call(ctx, "Publish", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- File 能力 ----

func (c *Client) List(ctx context.Context, req types.ListRequest) (*types.ListResult, error) {
	var out types.ListResult
	if err := c.call(ctx, "List", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error) {
	var out types.ReadResult
	if err := c.call(ctx, "Open", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) FileWrite(ctx context.Context, req types.FileWriteRequest) (*types.WriteResult, error) {
	var out types.WriteResult
	if err := c.call(ctx, "FileWrite", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Delete(ctx context.Context, req types.DeleteRequest) (*types.EmptyResult, error) {
	var out types.EmptyResult
	if err := c.call(ctx, "Delete", &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- echo（测试专用） ----

// Echo 调用测试专用 echo 插件（plugins/echo 固定实例键 "main"）。
func (c *Client) Echo(ctx context.Context, message string) (string, error) {
	req := types.EchoReq{InstanceRequest: types.InstanceRequest{InstanceID: types.EchoInstance}, Message: message}
	var out types.EchoResp
	if err := c.call(ctx, "Echo", &req, &out); err != nil {
		return "", err
	}
	return out.Message, nil
}

// SdkVersion 读插件声明的 SDK 版本（04 §3.3 握手；宿主比对）。
func (c *Client) SdkVersion(ctx context.Context, out *string) error {
	return c.call(ctx, "SdkVersion", &struct{}{}, out)
}

// ---- 断言 Client 实现全部能力接口（权威定义在 types，ADR-007） ----

var (
	_ types.DBQuery   = (*Client)(nil)
	_ types.DBWrite   = (*Client)(nil)
	_ types.MQConsume = (*Client)(nil)
	_ types.MQPublish = (*Client)(nil)
	_ types.FileRead  = (*Client)(nil)
	_ types.Echo      = (*Client)(nil)
	// 注：*Client 同时承载 DB 写(Write)与文件写(FileWrite)，方法名不同，
	// 故不满足 types.FileWrite 接口（其方法名 Write 与 DBWrite 冲突）；
	// 宿主侧直接调用 c.FileWrite 即可。能力名 file.write 对应 RPC "Plugin.FileWrite"。
)
