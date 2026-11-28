package plugin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/rpc"
	"os"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/loom-cli/loom-sdk/types"
)

// ---- 服务端实现（每 instance 一个独立服务对象，ADR-010） ----

// wildcardInstance 是 impls 注册表里的通配键（ADR-012）：单进程服务任意多实例的
// 插件（如 db-file）注册 `"*"` 一个实现，SDK 查表时先精确匹配、未命中再回退通配。
const wildcardInstance = "*"

// server 是插件进程内唯一的 RPC 服务对象。
//
// 并发模型（ADR-010 + 05 §3.6）：
//   - 注册表与取消表用 mu 保护，但**调用能力实现时不持锁**——否则 mq.consume
//     这类长调用（--wait 数十秒）会把同进程其他 instance 与 Cancel RPC 一起堵死；
//   - 取消按 instance 登记：宿主发 `Plugin.Cancel{InstanceID}` → 该 instance
//     在途调用的 ctx 被取消（软取消；进程不退出）。
type server struct {
	meta Meta

	mu      sync.Mutex
	db      map[string]DBQuery   // instanceID -> impl（"*"=通配）
	mq      map[string]MQConsume // instanceID -> impl
	file    map[string]FileRead  // instanceID -> impl
	dbw     map[string]DBWrite   // instanceID -> impl（可选）
	mqp     map[string]MQPublish // instanceID -> impl（可选）
	filew   map[string]FileWrite // instanceID -> impl（可选）
	echo    map[string]Echo      // instanceID -> impl（测试专用 kind）
	cancels map[string]context.CancelFunc
}

// newServer 构建按 instance 挂载的实现。
func newServer(meta Meta, impls map[string]any) *server {
	s := &server{
		meta:    meta,
		db:      map[string]DBQuery{},
		mq:      map[string]MQConsume{},
		file:    map[string]FileRead{},
		dbw:     map[string]DBWrite{},
		mqp:     map[string]MQPublish{},
		filew:   map[string]FileWrite{},
		echo:    map[string]Echo{},
		cancels: map[string]context.CancelFunc{},
	}
	for id, impl := range impls {
		s.register(id, impl)
	}
	return s
}

// lookup 查 instance 实现：先精确匹配，未命中再回退通配（ADR-012）。
func lookup[T any](m map[string]T, instanceID string) (T, bool) {
	if v, ok := m[instanceID]; ok {
		return v, true
	}
	if w, ok := m[wildcardInstance]; ok {
		return w, true
	}
	var zero T
	return zero, false
}

// pick 带锁查表（调用方不得在持锁状态下执行能力实现）。
func pick[T any](s *server, m map[string]T, instanceID string) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return lookup(m, instanceID)
}

// register 用类型断言把 impl 挂到能力集（04 §4 接口拆分，N13）。
func (s *server) register(id string, impl any) {
	switch v := impl.(type) {
	case DBQuery:
		s.db[id] = v
		if w, ok := impl.(DBWrite); ok {
			s.dbw[id] = w
		}
	case MQConsume:
		s.mq[id] = v
		if w, ok := impl.(MQPublish); ok {
			s.mqp[id] = w
		}
	case FileRead:
		s.file[id] = v
		if w, ok := impl.(FileWrite); ok {
			s.filew[id] = w
		}
	case Echo:
		s.echo[id] = v
	default:
		fmt.Fprintf(os.Stderr, "loom-sdk: instance %q: unknown impl type %T (ignored)\n", id, impl)
	}
}

// SdkVersion 是握手首个 RPC（04 §3.3）。
func (s *server) SdkVersion(_ struct{}, out *string) error {
	*out = s.meta.SDKVersion
	return nil
}

// Cancel 软取消某 instance 的在途调用（ADR-010；宿主命令超时/信号打断时发）。
func (s *server) Cancel(req types.InstanceRequest, out *types.EmptyResult) error {
	s.mu.Lock()
	cancel := s.cancels[req.InstanceID]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	*out = types.EmptyResult{}
	return nil
}

// newCtx 用请求里的 deadline 重建 ctx（ADR-010 软取消），并登记可取消句柄。
// 返回的 done 必须 defer 调用：注销登记 + 释放 ctx。
//
// net/rpc 层无 ctx 传递，deadline 经请求报文带过来；宿主主动 Cancel 走
// `Plugin.Cancel` RPC，命中同一登记表。
func (s *server) newCtx(req types.InstanceRequest) (context.Context, func()) {
	ctx := context.Background()
	// deadline 的 cancel 也要归还（否则 leak：deadline 计时器直到超时才释放）
	var stopDeadline context.CancelFunc
	if req.DeadlineUnixNano > 0 {
		ctx, stopDeadline = context.WithDeadline(ctx, time.Unix(0, req.DeadlineUnixNano))
	}
	ctx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	// 同 instance 若已有在途调用，其取消句柄被覆盖（单实例串行语义，05 §3.6）
	s.cancels[req.InstanceID] = cancel
	s.mu.Unlock()

	done := func() {
		s.mu.Lock()
		delete(s.cancels, req.InstanceID)
		s.mu.Unlock()
		cancel()
		if stopDeadline != nil {
			stopDeadline()
		}
	}
	return ctx, done
}

// ---- DB RPC（方法名满足 net/rpc 导出规则：导出类型+导出方法） ----

// Connect 为 instance 建立句柄（db/mq/file 各自的连接语义不同，但都是
// "为该 instance 准备好一个可用句柄"）。**按插件自身 kind 分派**（sdk 用
// meta.Kind 选实现集，插件作者无需感知）：否则 file/mq 插件永远拿不到连接，
// 只会看到 "no db impl for instance"——这是 M3 三插件接入时暴露的真实缺陷。
func (s *server) Connect(req types.ConnectReq, out *types.EmptyResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	switch s.meta.Kind {
	case "mq":
		c, ok := pick(s, s.mq, req.InstanceID)
		if !ok {
			return types.E(types.ErrUnknownInstance, "no mq impl for instance "+req.InstanceID)
		}
		if err := c.Connect(ctx, req.InstanceID, req.Config); err != nil {
			return types.FromError(err)
		}
	case "file":
		f, ok := pick(s, s.file, req.InstanceID)
		if !ok {
			return types.E(types.ErrUnknownInstance, "no file impl for instance "+req.InstanceID)
		}
		if err := f.Connect(ctx, req.InstanceID, req.Config); err != nil {
			return types.FromError(err)
		}
	default: // db
		d, ok := pick(s, s.db, req.InstanceID)
		if !ok {
			return types.E(types.ErrUnknownInstance, "no db impl for instance "+req.InstanceID)
		}
		if err := d.Connect(ctx, req.InstanceID, req.Config); err != nil {
			return types.FromError(err)
		}
	}
	*out = types.EmptyResult{}
	return nil
}

func (s *server) Query(req types.QueryRequest, out *types.QueryResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	d, ok := pick(s, s.db, req.InstanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no db impl for instance "+req.InstanceID)
	}
	res, err := d.Query(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Schema(req types.SchemaRequest, out *types.SchemaResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	d, ok := pick(s, s.db, req.InstanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no db impl for instance "+req.InstanceID)
	}
	res, err := d.Schema(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Write(req types.WriteRequest, out *types.WriteResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	w, ok := pick(s, s.dbw, req.InstanceID)
	if !ok {
		// 写接口未实现 → SERVICE_NOT_AVAILABLE（N13/退出码二分，05 §2.3）
		return types.E(types.ErrServiceNotAvailable, "db.write not implemented for instance "+req.InstanceID)
	}
	res, err := w.Write(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

// FileWrite 是 file 写 RPC（与 DB 写方法区分；能力名 file.write）。
func (s *server) FileWrite(req types.FileWriteRequest, out *types.WriteResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	w, ok := pick(s, s.filew, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "file.write not implemented for instance "+req.InstanceID)
	}
	res, err := w.Write(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Close(req types.InstanceRequest, out *types.EmptyResult) error {
	ctx, done := s.newCtx(req)
	defer done()
	if d, ok := pick(s, s.db, req.InstanceID); ok {
		_ = d.Close(ctx, req.InstanceID)
	}
	if c, ok := pick(s, s.mq, req.InstanceID); ok {
		_ = c.Close(ctx, req.InstanceID)
	}
	if f, ok := pick(s, s.file, req.InstanceID); ok {
		_ = f.Close(ctx, req.InstanceID)
	}
	*out = types.EmptyResult{}
	return nil
}

// Echo RPC（测试专用 kind）
func (s *server) Echo(req types.EchoReq, out *types.EchoResp) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	e, ok := pick(s, s.echo, req.InstanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no echo impl for instance "+req.InstanceID)
	}
	res, err := e.Echo(ctx, req.Message)
	if err != nil {
		return types.FromError(err)
	}
	*out = types.EchoResp{Message: res}
	return nil
}

// ---- MQ / File 读 RPC ----
// 方法与 DB 同构：查表 → 重建 ctx → 调用实现（不持锁）。

func (s *server) Consume(req types.ConsumeRequest, out *types.ConsumeResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	c, ok := pick(s, s.mq, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "mq.consume not implemented for instance "+req.InstanceID)
	}
	res, err := c.Consume(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Publish(req types.PublishRequest, out *types.PublishResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	p, ok := pick(s, s.mqp, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "mq.publish not implemented for instance "+req.InstanceID)
	}
	res, err := p.Publish(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) List(req types.ListRequest, out *types.ListResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	f, ok := pick(s, s.file, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "file.list not implemented for instance "+req.InstanceID)
	}
	res, err := f.List(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Open(req types.OpenRequest, out *types.ReadResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	f, ok := pick(s, s.file, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "file.open not implemented for instance "+req.InstanceID)
	}
	res, err := f.Open(ctx, req)
	if err != nil {
		return types.FromError(err)
	}
	*out = *res
	return nil
}

func (s *server) Delete(req types.DeleteRequest, out *types.EmptyResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	w, ok := pick(s, s.filew, req.InstanceID)
	if !ok {
		return types.E(types.ErrServiceNotAvailable, "file.delete not implemented for instance "+req.InstanceID)
	}
	if _, err := w.Delete(ctx, req); err != nil {
		return types.FromError(err)
	}
	*out = types.EmptyResult{}
	return nil
}

// ---- go-plugin 握手 ----

type goPluginImpl struct{ s *server }

func (gp *goPluginImpl) Server(*plugin.MuxBroker) (interface{}, error) {
	return gp.s, nil
}
func (gp *goPluginImpl) Client(*plugin.MuxBroker, *rpc.Client) (interface{}, error) {
	return nil, errors.New("client side not used")
}

// Handshake 插件角色配置（宿主侧必须用相同 key/value，见 types 常量）。
var Handshake = plugin.HandshakeConfig{
	ProtocolVersion:  types.ProtocolVersion,
	MagicCookieKey:   types.MagicCookieKey,
	MagicCookieValue: types.MagicCookieValue,
}

// Serve 注册实现并阻塞（标准的 go-plugin 服务端入口）。
//
// **stdout 纪律（H8/ADR-006 落地的关键事实）**：
//   - go-plugin 的握手协议行用 fmt.Printf 写 os.Stdout（server.go），随后
//     它自己把 os.Stdout 替换为捕获管道（stdout_w）。因此 SDK **绝不能**在此
//     之前把 os.Stdout 重定向到 stderr——那会掐断握手（H8 风险落地为禁令）。
//   - SDK 能做的：把 app 层 logger 指向 stderr；插件作者的用户输出（fmt.Println）
//     会进 go-plugin 的 stdio 管道，宿主侧必须消费（SyncStdout 或丢弃）。
//   - 真正的 stdout 防线在**宿主**：它读插件独立 StdoutPipe 并校验"恰一行 JSON"，
//     非信封判 PLUGIN_CRASHED（ADR-006/M1 stdout 混沌测试）。
func Serve(meta Meta, impls map[string]any) {
	// app 层日志走 stderr（信封唯一性不靠它，靠宿主防线）
	log.SetOutput(os.Stderr)

	s := newServer(meta, impls)
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: Handshake,
		Plugins: map[string]plugin.Plugin{
			"loom": &goPluginImpl{s},
		},
		// go-plugin 内部以 hclog JSON 格式把调试行写到 stderr（每次调用 2~4 行）。
		// 宿主已通过信封承载全部可观测信息，这些行对使用者只是噪音，故静默。
		// 注意：只关日志，不动 stdout（握手行必须留在 stdout，见上方 H8 说明）。
		Logger: hclog.NewNullLogger(),
	})
	// 永不返回（除非进程退出）
}

// ---- 宿主侧 client 辅助 ----
// 宿主 internal/runtime 自行管理 go-plugin client（spawn 在宿主侧）；
// SDK 只作为插件端协议与类型源，不反向引入 host（ADR-007 依赖方向）。
