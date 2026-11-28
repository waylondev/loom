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
	"net/rpc"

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
// 注意：ctx 取消只能让宿主侧调用及时返回（不泄漏 goroutine），
// 真正让插件停止的是 request 报文里的 DeadlineUnixNano（ADR-010 软取消）。
func (c *Client) call(ctx context.Context, method string, args, reply any) error {
	type result struct {
		err error
	}
	ch := make(chan result, 1)
	go func() {
		ch <- result{err: c.rpc.Call(c.name+"."+method, args, reply)}
	}()
	select {
	case <-ctx.Done():
		return types.E(types.ErrTimeout, "rpc call "+method+" cancelled by host deadline")
	case r := <-ch:
		return r.err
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
