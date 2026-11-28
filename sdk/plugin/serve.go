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

	"github.com/hashicorp/go-plugin"
	"github.com/loom-cli/loom-sdk/types"
)

// ---- 服务端实现（每 instance 一个独立服务对象，ADR-010） ----

// wildcardInstance 是 impls 注册表里的通配键（ADR-012）：单进程服务任意多实例的
// 插件（如 db-file）注册 `"*"` 一个实现，SDK 查表时先精确匹配、未命中再回退通配。
const wildcardInstance = "*"

type server struct {
	meta  Meta
	mu    sync.Mutex
	db    map[string]DBQuery   // instanceID -> impl（"*"=通配）
	mq    map[string]MQConsume // instanceID -> impl
	file  map[string]FileRead  // instanceID -> impl
	dbw   map[string]DBWrite   // instanceID -> impl（可选）
	mqp   map[string]MQPublish // instanceID -> impl（可选）
	filew map[string]FileWrite // instanceID -> impl（可选）
	echo  map[string]Echo      // instanceID -> impl（测试专用 kind）
}

// newServer 构建按 instance 挂载的实现。
func newServer(meta Meta, impls map[string]any) *server {
	s := &server{
		meta:  meta,
		db:    map[string]DBQuery{},
		mq:    map[string]MQConsume{},
		file:  map[string]FileRead{},
		dbw:   map[string]DBWrite{},
		mqp:   map[string]MQPublish{},
		filew: map[string]FileWrite{},
		echo:  map[string]Echo{},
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

// newCtx 用请求里的 deadline 重建 ctx（ADR-010 软取消）。
// net/rpc 层无 ctx 传递，deadline 经请求报文带过来。
func newCtx(req types.InstanceRequest) context.Context {
	ctx := context.Background()
	if req.DeadlineUnixNano > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(0, req.DeadlineUnixNano))
		_ = cancel
	}
	return ctx
}

// ---- DB RPC（方法名满足 net/rpc 导出规则：导出类型+导出方法） ----

// Connect 建立 db 连接（每 instance 一次；幂等可重入）。
func (s *server) Connect(req types.ConnectReq, out *types.EmptyResult) error {
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := lookup(s.db, req.InstanceID)
	if !ok {
		return types.E(types.ErrUnknownInstance, "no db impl for instance "+req.InstanceID)
	}
	if err := d.Connect(ctx, req.InstanceID, req.Config); err != nil {
		return types.FromError(err)
	}
	*out = types.EmptyResult{}
	return nil
}

func (s *server) Query(req types.QueryRequest, out *types.QueryResult) error {
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := lookup(s.db, req.InstanceID)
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
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := lookup(s.db, req.InstanceID)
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
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := lookup(s.dbw, req.InstanceID)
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
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := lookup(s.filew, req.InstanceID)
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
	ctx := newCtx(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := lookup(s.db, req.InstanceID); ok {
		_ = d.Close(ctx, req.InstanceID)
	}
	if c, ok := lookup(s.mq, req.InstanceID); ok {
		_ = c.Close(ctx, req.InstanceID)
	}
	if f, ok := lookup(s.file, req.InstanceID); ok {
		_ = f.Close(ctx, req.InstanceID)
	}
	*out = types.EmptyResult{}
	return nil
}

// Echo RPC（测试专用 kind）
func (s *server) Echo(req types.EchoReq, out *types.EchoResp) error {
	ctx := newCtx(req.InstanceRequest)
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := lookup(s.echo, req.InstanceID)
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
	})
	// 永不返回（除非进程退出）
}

// ---- 宿主侧 client 辅助 ----
// 宿主 internal/runtime 自行管理 go-plugin client（spawn 在宿主侧）；
// SDK 只作为插件端协议与类型源，不反向引入 host（ADR-007 依赖方向）。
