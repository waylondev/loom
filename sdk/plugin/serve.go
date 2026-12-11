package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/rpc"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/waylondev/loom/sdk/types"
)

// ---- 服务端实现（每 instance 一个独立服务对象，ADR-010） ----

// wildcardInstance 是 impls 注册表里的通配键（ADR-012）：单进程服务任意多实例的
// 插件（如 db-file）注册 `"*"` 一个实现，SDK 查表时先精确匹配、未命中再回退通配。
const wildcardInstance = "*"

// server 是插件进程内唯一的 RPC 服务对象。
//
// ADR-041（元驱动）：能力从「每 kind 一组 map + 每能力一个 RPC 方法」收敛为
// **单一 Handler 注册表 + 通用 Invoke**。新增能力不再需要改 serve.go——插件
// 作者只在 manifest 声明 + Handler.Invoke 里加一个 case。
//
// 并发模型（ADR-010 + 05 §3.6）：
//   - 注册表与取消表用 mu 保护，但**调用能力实现时不持锁**——否则长调用
//     （如 mq.consume 的 --wait 数十秒）会把同进程其他 instance 与 Cancel RPC
//     一起堵死；
//   - 取消按 instance 登记：宿主发 `Plugin.Cancel{InstanceID}` → 该 instance
//     在途调用的 ctx 被取消（软取消；进程不退出）。
type server struct {
	meta Meta

	mu       sync.Mutex
	handlers map[string]types.Handler // instanceID -> impl（"*"=通配）
	cancels  map[string]context.CancelFunc
}

// newServer 构建按 instance 挂载的实现。
func newServer(meta Meta, impls map[string]any) *server {
	s := &server{
		meta:     meta,
		handlers: map[string]types.Handler{},
		cancels:  map[string]context.CancelFunc{},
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

// register 用类型断言把 impl 挂到 Handler 注册表（N13）。
//
// ADR-041：唯一实现接口是 types.Handler，故只需一个类型断言。旧模型的
// DBQuery/MQConsume/FileRead/Cache/Echo 多接口断言全部删除。
func (s *server) register(id string, impl any) {
	if h, ok := impl.(types.Handler); ok {
		s.handlers[id] = h
		return
	}
	fmt.Fprintf(os.Stderr, "loom-sdk: instance %q: impl %T does not implement types.Handler (ignored)\n", id, impl)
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

// Connect 为 instance 建立句柄（连接型能力的前置；协议级操作，ADR-010）。
func (s *server) Connect(req types.ConnectReq, out *types.EmptyResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	h, ok := pick(s, s.handlers, req.InstanceID)
	if !ok {
		return types.Wire(types.E(types.ErrUnknownInstance, "no impl for instance "+req.InstanceID))
	}
	if err := h.Connect(ctx, req.InstanceID, req.Config); err != nil {
		return types.Wire(err)
	}
	*out = types.EmptyResult{}
	return nil
}

// Invoke 是通用能力分派（ADR-041 核心）：唯一的能力 RPC 方法。
//
// 宿主把「能力名 + 参数」装进 InvokeRequest，本方法查表取 Handler，转发给
// Handler.Invoke。能力签名（入参/出参 schema）由插件 manifest 自述，
// 本方法不做任何能力名枚举或参数校验——那是插件侧的责任（它最懂自己的契约）。
func (s *server) Invoke(req types.InvokeRequest, out *types.InvokeResult) error {
	ctx, done := s.newCtx(req.InstanceRequest)
	defer done()
	h, ok := pick(s, s.handlers, req.InstanceID)
	if !ok {
		return types.Wire(types.E(types.ErrUnknownInstance, "no impl for instance "+req.InstanceID))
	}
	res, err := h.Invoke(ctx, req.InstanceID, req.Capability, req.Params)
	if err != nil {
		return types.Wire(err)
	}
	// 出参是"任意 JSON 值"，但 gob 只认 init 里注册过的具体类型：插件若返回
	// [][]any / []string 这类合法的 JSON 数组，不规整就会在编码端失败，宿主
	// 收到的是 `reading body unexpected EOF`（ADR-041 出参契约 / 04 §4.2）。
	// 结构体同理——Canonical 在这里提前判死并给出路径与类型名，而不是等编码端爆。
	canon, cerr := types.Canonical(res)
	if cerr != nil {
		return types.Wire(types.E(types.ErrGeneric, cerr.Error()))
	}
	out.Result = canon
	return nil
}

// Close 释放 instance 句柄。
func (s *server) Close(req types.InstanceRequest, out *types.EmptyResult) error {
	ctx, done := s.newCtx(req)
	defer done()
	if h, ok := pick(s, s.handlers, req.InstanceID); ok {
		_ = h.Close(ctx, req.InstanceID)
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

// ---- 插件侧 stderr 噪音过滤（ADR-087） ----

// pluginNoise 是 go-plugin 自身写到标准库 log 的生命周期噪音特征。
//
// 为什么必须在这里丢：go-plugin 的 rpc_server.go 在 RPC 服务关闭时直接
// `log.Printf("plugin: plugin server: accept unix /tmp/plugin…: use of closed network connection")`，
// 这一行**不经过** ServeConfig.Logger（hclog），所以 hclog.NewNullLogger() 关不掉它。
// 对 agent 而言 "stderr 非空 ≈ 这次调用出事了"，一行假告警就足以让上层误判，
// 甚至触发不必要的重试。在产生地过滤，比要求每个消费方各自白名单更可靠。
//
// 只丢"插件运行期内部生命周期"这一类；插件作者自己的 log 输出原样透传。
// 调试期可用 LOOM_PLUGIN_DEBUG=1 关闭过滤（只影响插件自身，不影响信封）。
var pluginNoise = []string{
	"plugin: plugin server:",
	"use of closed network connection",
}

// noiseFilter 是一个极小写入器：命中噪音特征的行丢弃，其余原样透传。
type noiseFilter struct{ w io.Writer }

func (f noiseFilter) Write(p []byte) (int, error) {
	line := string(p)
	for _, n := range pluginNoise {
		if strings.Contains(line, n) && strings.Contains(line, "plugin") {
			return len(p), nil
		}
	}
	return f.w.Write(p)
}

// stderrSink 返回插件日志该去的目标：默认过滤噪音，LOOM_PLUGIN_DEBUG 时直通。
func stderrSink() io.Writer {
	if os.Getenv("LOOM_PLUGIN_DEBUG") != "" {
		return os.Stderr
	}
	return noiseFilter{w: os.Stderr}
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
	// app 层日志走 stderr（信封唯一性不靠它，靠宿主防线），但要滤掉 go-plugin 自身的
	// RPC 关闭噪音（ADR-087）：agent 拿 stderr 非空当故障信号。
	log.SetOutput(stderrSink())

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
