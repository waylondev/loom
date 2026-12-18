// Command loom-plugin-grpc-raw 是 kind=grpc 的第一个驱动（ADR-128）：
// 通用 gRPC **一元**调用 + 由描述符集派生的能力面。
//
// 能力面：
//
//	grpc.call              任意一元方法（--method pkg.Svc/Method + --request JSON）→ audit_class=write
//	grpc.<pkg>_<svc>_<m>   描述符集派生的具名能力（字段展开成 flag）        → audit_class=write
//
// 三条刻意的边界（与 http 插件逐条对齐，理由见 ADR-059/088/128）：
//
//   - **gRPC 状态码是数据不是错误**：只有传输层失败（连接不上、超时、被取消）才进
//     error；`NOT_FOUND`/`INVALID_ARGUMENT` 这类**服务端回了话**的失败是 result.status_code，
//     由 agent 决定下一步。把 404 当异常会让"用 NOT_FOUND 遮掩未授权"的服务永远调不通。
//   - **不重试、不重连、不做 deadline 之外的等待**：一次调用一次往返（ADR-009）。
//   - **不解析 .proto 文本**：事实源只有描述符集（反射或 protoc 产物），见 ADR-128。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/waylondev/loom/sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

const (
	kind       = "grpc"
	driver     = "raw"
	version    = "0.2.0"
	sdkVersion = types.SDKVersion

	// defaultMaxRecv 与 gRPC 默认一致（4 MiB）；显式写出来是为了让"为什么大响应被截"
	// 有一个可查的旋钮，而不是让 agent 面对一条 code=ResourceExhausted 猜。
	defaultMaxRecv = 4 << 20
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind              string                     `json:"kind"`
	Driver            string                     `json:"driver"`
	Version           string                     `json:"version"`
	SDKVersion        string                     `json:"sdk_version"`
	Capabilities      []string                   `json:"capabilities"`
	ConfigSchemas     map[string]json.RawMessage `json:"config_schemas,omitempty"`
	OutputSchemas     map[string]json.RawMessage `json:"output_schemas,omitempty"`
	WriteCapabilities []string                   `json:"write_capabilities,omitempty"`
}

// grpcOutputSchema 是所有能力共用的出参形状。
var grpcOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "status_code": {"type": "integer", "description": "gRPC 状态码（0=OK）；非 0 是**数据**不是错误"},
    "status_message": {"type": "string", "description": "状态描述原文"},
    "response": {"type": "string", "description": "响应消息的 protojson 原文（字段名用 proto 原名）；非 OK 时为 \"\""},
    "metadata": {"type": "object", "description": "响应 header 与 trailer 合并（键小写，多值以 \", \" 连接）", "additionalProperties": {"type": "string"}},
    "request": {"type": "object", "description": "实际发出的调用坐标（凭据已脱敏）",
      "properties": {"method": {"type": "string"}, "target": {"type": "string"}},
      "required": ["method", "target"]}
  },
  "required": ["status_code", "status_message", "response", "metadata", "request"]
}`)

// instance 是一个 gRPC 实例的调用上下文。
type instance struct {
	target    string
	conn      *grpc.ClientConn
	creds     credentials.TransportCredentials
	authority string
	maxRecv   int
	defMD     map[string]string
	spec      *descriptorIndex
	methods   map[string]protoreflect.MethodDescriptor // 能力名 → 方法（spec 派生）
	secrets   []string
}

// impl 实现 types.Handler（ADR-041 唯一接口）。
type impl struct {
	mu    sync.Mutex
	insts map[string]*instance
}

func (h *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	in, err := newInstance(cfg)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.insts[instanceID] = in
	h.mu.Unlock()
	return nil
}

func (h *impl) Close(ctx context.Context, instanceID string) error {
	h.mu.Lock()
	in, ok := h.insts[instanceID]
	delete(h.insts, instanceID)
	h.mu.Unlock()
	if ok && in.conn != nil {
		_ = in.conn.Close()
	}
	return nil
}

func (h *impl) get(instanceID string) (*instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in, ok := h.insts[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "instance "+instanceID+" 未连接（Connect 未执行）")
	}
	return in, nil
}

func (h *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	in, err := h.get(instanceID)
	if err != nil {
		return nil, err
	}
	if capability == "grpc.call" {
		method, _ := params["method"].(string)
		md, merr := in.method(method)
		if merr != nil {
			return nil, merr
		}
		return in.call(ctx, md, params)
	}
	md, ok := in.methods[capability]
	if !ok {
		if in.spec == nil {
			return nil, types.E(types.ErrServiceNotAvailable, capability+
				" 需要实例配置 config.spec（描述符集路径；spec 派生能力的消息类型只能来自它）")
		}
		return nil, types.E(types.ErrServiceNotAvailable,
			capability+" 不在 config.spec 的方法索引里（声明与描述符集可能不是同一份；重跑 spec 并同步 spec_sha256）")
	}
	return in.call(ctx, md, params)
}

// method 解析 grpc.call 的 --method（描述符集是必需的：没有消息类型就构造不出请求）。
func (in *instance) method(full string) (protoreflect.MethodDescriptor, error) {
	if in.spec == nil {
		return nil, types.E(types.ErrServiceNotAvailable,
			"grpc.call 需要实例配置 config.spec（描述符集）；没有描述符就无法知道请求/响应的消息类型")
	}
	return in.spec.method(full)
}

// ---- 建连 ----

// instanceKeys 是本插件认的实例配置键（config: 下面那一层）。
//
// 为什么要显式列出来：宿主只校验 instance 顶层的键（id/plugin/config/…），`config:` 里拼错的键
// 会一路传到这里被静默忽略——而 `spec_sha256` 拼错等于**漂移检测没开**，用户还以为开着。
// 同一件事在 flag 层已经定过口径（ADR-118：拼错的键不会被静默忽略），配置层不该更宽松。
var instanceKeys = map[string]string{
	"url":            "目标地址 host:port（或顶层 dsn）",
	"tls":            "true/false；缺省明文",
	"ca_file":        "私有 CA（PEM），仅 tls=true",
	"client_cert":    "mTLS 客户端证书，需与 client_key 同时给",
	"client_key":     "mTLS 客户端私钥",
	"authority":      ":authority 覆盖（虚拟主机/网关路由）",
	"max_recv_bytes": "单条响应上限（字节，默认 4 MiB）",
	"metadata":       "每次调用都带的 metadata（JSON 对象）",
	"spec":           "描述符集路径（spec 派生能力的消息类型来源）",
	"spec_sha256":    "描述符集摘要；与声明不一致即 fail-closed",
}

func checkInstanceKeys(p map[string]string) error {
	var bad []string
	for k := range p {
		if _, ok := instanceKeys[k]; !ok {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	known := make([]string, 0, len(instanceKeys))
	for k := range instanceKeys {
		known = append(known, k)
	}
	sort.Strings(known)
	return types.E(types.ErrBadArgument, "config 里有本插件不认识的键: "+strings.Join(bad, ", ")+
		"（认识的有: "+strings.Join(known, ", ")+"）；拼错的键不会被静默忽略")
}

func newInstance(cfg types.ConnConfig) (*instance, error) {
	p := cfg.Params
	if err := checkInstanceKeys(p); err != nil {
		return nil, err
	}

	target := strings.TrimSpace(p["url"])
	if target == "" {
		target = strings.TrimSpace(cfg.DSN)
	}
	if target == "" {
		return nil, types.E(types.ErrConnectFailed, "instance 缺少 url（config.url 或 dsn，形如 host:port）")
	}
	if strings.Contains(target, "://") {
		return nil, types.E(types.ErrBadArgument,
			"url 只写 host:port（scheme 由 tls=true/false 表达）: "+target)
	}

	creds, err := grpcCreds(p)
	if err != nil {
		return nil, err
	}

	maxRecv := defaultMaxRecv
	if v := strings.TrimSpace(p["max_recv_bytes"]); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n <= 0 {
			return nil, types.E(types.ErrBadArgument, "max_recv_bytes 必须是正整数: "+v)
		}
		maxRecv = n
	}

	defMD, err := metadataFromConfig(p["metadata"])
	if err != nil {
		return nil, err
	}

	in := &instance{
		target:    target,
		creds:     creds,
		authority: strings.TrimSpace(p["authority"]),
		maxRecv:   maxRecv,
		defMD:     defMD,
		methods:   map[string]protoreflect.MethodDescriptor{},
	}
	if err := in.loadSpec(p); err != nil {
		return nil, err
	}

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxRecv)),
		grpc.WithUserAgent("loom/" + version),
	}
	if in.authority != "" {
		opts = append(opts, grpc.WithAuthority(in.authority))
	}
	// NewClient 是**惰性**的：不在这里建连（Connect 期就该是纯解析，ADR-010 的一次性语义），
	// 真正失败会在第一次调用时以 CONNECT_FAILED 报出原文。
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	in.conn = conn
	return in, nil
}

// grpcCreds 决定传输安全（显式两态：tls=true 或明文）。
func grpcCreds(p map[string]string) (credentials.TransportCredentials, error) {
	useTLS := false
	if v := strings.TrimSpace(p["tls"]); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "tls 只接受 true/false: "+v)
		}
		useTLS = b
	}
	if !useTLS {
		// 明文是显式选择：gRPC 的 h2c 在企业内网很常见，但不该是"忘了配 tls"的默认终点。
		if strings.TrimSpace(p["ca_file"]) != "" || strings.TrimSpace(p["client_cert"]) != "" {
			return nil, types.E(types.ErrBadArgument, "ca_file/client_cert 只在 tls=true 时有效")
		}
		return insecure.NewCredentials(), nil
	}

	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca := strings.TrimSpace(p["ca_file"]); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, types.E(types.ErrConnectFailed, err.Error())
		}
		pool, perr := x509.SystemCertPool()
		if perr != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, types.E(types.ErrConnectFailed, "ca_file 里没有可用的 PEM 证书: "+ca)
		}
		cfg.RootCAs = pool
	}
	certFile, keyFile := strings.TrimSpace(p["client_cert"]), strings.TrimSpace(p["client_key"])
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, types.E(types.ErrBadArgument, "mTLS 需要 client_cert 与 client_key 同时给出")
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, types.E(types.ErrConnectFailed, err.Error())
		}
		cfg.Certificates = append(cfg.Certificates, pair)
	}
	return credentials.NewTLS(cfg), nil
}

// loadSpec 按 instance.config 读描述符集并校验摘要（与 http 插件同一套键名，ADR-128）。
func (in *instance) loadSpec(p map[string]string) error {
	path := strings.TrimSpace(p["spec"])
	if path == "" {
		return nil
	}
	idx, err := loadDescriptorSet(path)
	if err != nil {
		return err
	}
	if want := strings.TrimSpace(p["spec_sha256"]); want != "" && !strings.EqualFold(want, idx.SHA256) {
		return types.E(types.ErrGeneric, fmt.Sprintf(
			"描述符集与能力声明不是同一份：config.spec_sha256=%s，磁盘上 %s 的摘要是 %s；请重新生成能力声明（loom-plugin-grpc-raw spec --file %s）",
			want, path, idx.SHA256, path))
	}
	in.spec = idx
	in.methods = idx.capabilityMethods()
	return nil
}

// ---- 调用 ----

func (in *instance) call(ctx context.Context, md protoreflect.MethodDescriptor, params map[string]any) (any, error) {
	if md.IsStreamingServer() {
		return in.callStream(ctx, md, params)
	}
	inMsg, err := buildRequest(md, params)
	if err != nil {
		return nil, err
	}

	mdPairs := map[string]string{}
	for k, v := range in.defMD {
		mdPairs[k] = v
	}
	extra, err := metadataFromAny(params["metadata"])
	if err != nil {
		return nil, err
	}
	for k, v := range extra {
		mdPairs[k] = v // 逐请求覆盖实例默认
	}
	if len(mdPairs) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, metadata.New(mdPairs))
	}

	outMsg := dynamicpb.NewMessage(md.Output())
	var hdr, trl metadata.MD
	start := time.Now()
	callErr := in.conn.Invoke(ctx, fullMethod(md), inMsg, outMsg, grpc.Header(&hdr), grpc.Trailer(&trl))
	_ = start

	res := map[string]any{
		"status_code":    int32(0),
		"status_message": "",
		"response":       "",
		"metadata":       mergeMD(hdr, trl),
		"request":        map[string]any{"method": fullMethod(md), "target": in.redact(in.target)},
	}
	if callErr != nil {
		if fatal := transportFailure(ctx, callErr); fatal != nil {
			return nil, fatal
		}
		st := status.Convert(callErr)
		res["status_code"] = int32(st.Code())
		res["status_message"] = st.Message()
		return res, nil
	}

	raw, merr := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: false}.Marshal(outMsg)
	if merr != nil {
		return nil, types.E(types.ErrGeneric, "响应消息无法序列化成 JSON: "+merr.Error())
	}
	res["response"] = string(raw)
	return res, nil
}

// callStream 收服务端流：收到 --max-messages 条就关流（truncated），收到 EOF 就是自然结束。
//
// 为什么"有界"：一次调用一个进程，无限流会挂死 Agent。为什么"已收到的数据不丢"：
// 流中途断掉时那一半数据是真到过线上的（I4），丢掉它比返回一个完整错误更糟——
// 所以 messages 照返、complete:false、错误码进 result 而不是 error。
func (in *instance) callStream(ctx context.Context, md protoreflect.MethodDescriptor, params map[string]any) (any, error) {
	inMsg, err := buildRequest(md, params)
	if err != nil {
		return nil, err
	}
	limit := 100
	if v, ok := params["max_messages"]; ok && v != nil {
		n, err := asInt(v)
		if err != nil {
			return nil, err
		}
		if n <= 0 {
			return nil, types.E(types.ErrBadArgument, "--max-messages 必须 >= 1（它是一条流的上限）")
		}
		limit = int(n)
	}

	mdPairs := map[string]string{}
	for k, v := range in.defMD {
		mdPairs[k] = v
	}
	extra, err := metadataFromAny(params["metadata"])
	if err != nil {
		return nil, err
	}
	for k, v := range extra {
		mdPairs[k] = v
	}
	if len(mdPairs) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, metadata.New(mdPairs))
	}

	res := map[string]any{
		"status_code":    int32(0),
		"status_message": "",
		"messages":       []string{},
		"count":          0,
		"truncated":      false,
		"complete":       true,
		"metadata":       map[string]string{},
		"request":        map[string]any{"method": fullMethod(md), "target": in.redact(in.target), "stream": "server"},
	}

	sd := &grpc.StreamDesc{StreamName: string(md.Name()), ServerStreams: true}
	cs, err := in.conn.NewStream(ctx, sd, fullMethod(md))
	if err != nil {
		if fatal := transportFailure(ctx, err); fatal != nil {
			return nil, fatal
		}
		st := status.Convert(err)
		res["status_code"] = int32(st.Code())
		res["status_message"] = st.Message()
		return res, nil
	}
	if err := cs.SendMsg(inMsg); err != nil {
		if fatal := transportFailure(ctx, err); fatal != nil {
			return nil, fatal
		}
		st := status.Convert(err)
		res["status_code"] = int32(st.Code())
		res["status_message"] = st.Message()
		return res, nil
	}
	if err := cs.CloseSend(); err != nil {
		if fatal := transportFailure(ctx, err); fatal != nil {
			return nil, fatal
		}
	}

	msgs := []string{}
	for {
		if len(msgs) >= limit {
			res["truncated"] = true
			res["complete"] = false
			break
		}
		outMsg := dynamicpb.NewMessage(md.Output())
		recvErr := cs.RecvMsg(outMsg)
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			if len(msgs) == 0 {
				if fatal := transportFailure(ctx, recvErr); fatal != nil {
					return nil, fatal
				}
				st := status.Convert(recvErr)
				res["status_code"] = int32(st.Code())
				res["status_message"] = st.Message()
				return res, nil
			}
			st := status.Convert(recvErr)
			res["error_status_code"] = int32(st.Code())
			res["error_message"] = st.Message()
			res["complete"] = false
			break
		}
		raw, merr := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: false}.Marshal(outMsg)
		if merr != nil {
			return nil, types.E(types.ErrGeneric, "响应消息无法序列化成 JSON: "+merr.Error())
		}
		msgs = append(msgs, string(raw))
	}
	res["messages"] = msgs
	res["count"] = len(msgs)
	if hdr, herr := cs.Header(); herr == nil {
		res["metadata"] = mergeMD(hdr, nil)
	}
	if trl := cs.Trailer(); trl != nil {
		merged := res["metadata"].(map[string]string)
		for k, v := range mergeMD(nil, trl) {
			merged[k] = v
		}
	}
	return res, nil
}

// transportFailure 判断"这次失败是不是根本没走到服务端"。走到服务端的失败是数据。
//
// 三个必然是传输层的码：Unavailable（连不上）、DeadlineExceeded（超时）、Canceled（取消）。
// 其余（NotFound / InvalidArgument / PermissionDenied / Internal …）都意味着对端回了话，
// 按 ADR-059 的口径是 result.status_code，不是 error。
func transportFailure(ctx context.Context, err error) error {
	st := status.Convert(err)
	switch st.Code() {
	case codes.Unavailable:
		// 宿主 ctx 到期也会走到 Unavailable/DeadlineExceeded，按 ctx 优先归因（与 http 插件一致）
		if ce := ctx.Err(); ce != nil {
			if ce == context.DeadlineExceeded {
				return types.E(types.ErrTimeout, err.Error())
			}
			return types.E(types.ErrCancelled, err.Error())
		}
		return types.E(types.ErrConnectFailed, err.Error())
	case codes.DeadlineExceeded:
		return types.E(types.ErrTimeout, err.Error())
	case codes.Canceled:
		return types.E(types.ErrCancelled, err.Error())
	}
	return nil
}

// buildRequest 把入参变成请求消息。
//
// 两条路**互斥**：`--request` 给整条 JSON，或按字段 flag 逐个给。
// 同时给就报错——静默合并（"flag 覆盖 JSON 里的字段"）会让 agent 以为自己改了某个值，
// 而实际发出去的可能是另一条消息（ADR-126 同一条）。
func buildRequest(md protoreflect.MethodDescriptor, params map[string]any) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(md.Input())

	rawJSON, _ := params["request"].(string)
	rawJSON = strings.TrimSpace(rawJSON)

	fields := md.Input().Fields()
	type provided struct {
		fd protoreflect.FieldDescriptor
		v  any
	}
	var given []provided
	for k := 0; k < fields.Len(); k++ {
		fd := fields.Get(k)
		flag := kebab(string(fd.Name()))
		v, ok := params[flag]
		if !ok || v == nil {
			continue
		}
		if s, isStr := v.(string); isStr && s == "" {
			continue // 空字符串 == 没给（flags 无法表达"显式空串"，见 ADR-128 边界）
		}
		// 布尔 false 是 proto 的默认值，且宿主对 bool flag **总是**下发（不判 Changed：
		// "没写 --x" 与 "--x=false" 在语义上就是同一件事）。所以 false 一律按"没给"处理，
		// 否则每个带 bool 字段的方法都会和 --request 假冲突——实测过，agent 只会看到
		// 一句"不能同时给"，然后以为自己多写了个 flag。
		if b, isBool := v.(bool); isBool && !b {
			continue
		}
		given = append(given, provided{fd: fd, v: v})
	}

	if rawJSON != "" {
		if len(given) > 0 {
			names := make([]string, 0, len(given))
			for _, g := range given {
				names = append(names, "--"+kebab(string(g.fd.Name())))
			}
			return nil, types.E(types.ErrBadArgument,
				"--request 与字段 flag（"+strings.Join(names, ", ")+"）不能同时给：请二选一，避免"+
					"\"我改了哪个字段\"变成需要猜的事")
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal([]byte(rawJSON), msg); err != nil {
			return nil, types.E(types.ErrBadArgument, "--request 不是合法的请求 JSON: "+err.Error())
		}
		return msg, nil
	}

	// oneof：同一组里给了两个成员，命令行没有"后写覆盖前写"的语义，只能报错。
	oneofs := md.Input().Oneofs()
	_ = oneofs
	chosen := map[protoreflect.FullName]string{}
	for _, g := range given {
		if od := g.fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
			if prev, dup := chosen[od.FullName()]; dup {
				return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
					"--%s 与 --%s 属于同一个 oneof（%s）：只能给一个", prev, kebab(string(g.fd.Name())), od.Name()))
			}
			chosen[od.FullName()] = kebab(string(g.fd.Name()))
		}
		if err := setScalar(msg, g.fd, g.v); err != nil {
			return nil, err
		}
	}
	return msg, nil
}

// setScalar 把一个 flag 值写进消息（类型转换失败就说清楚是哪个字段）。
func setScalar(msg *dynamicpb.Message, fd protoreflect.FieldDescriptor, v any) error {
	name := kebab(string(fd.Name()))
	switch fd.Kind() {
	case protoreflect.StringKind:
		s, ok := v.(string)
		if !ok {
			return types.E(types.ErrBadArgument, "--"+name+" 需要字符串")
		}
		msg.Set(fd, protoreflect.ValueOfString(s))
	case protoreflect.BytesKind:
		s, ok := v.(string)
		if !ok {
			return types.E(types.ErrBadArgument, "--"+name+" 需要 base64 字符串")
		}
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return types.E(types.ErrBadArgument, "--"+name+" 不是合法的 base64: "+err.Error())
		}
		msg.Set(fd, protoreflect.ValueOfBytes(raw))
	case protoreflect.BoolKind:
		b, err := asBool(v)
		if err != nil {
			return types.E(types.ErrBadArgument, "--"+name+" 需要 true/false")
		}
		msg.Set(fd, protoreflect.ValueOfBool(b))
	case protoreflect.EnumKind:
		s, _ := v.(string)
		desc := fd.Enum().Values().ByName(protoreflect.Name(s))
		if desc == nil {
			// 也接受数字
			if n, err := strconv.ParseInt(s, 10, 32); err == nil {
				msg.Set(fd, protoreflect.ValueOfEnum(protoreflect.EnumNumber(n)))
				return nil
			}
			return types.E(types.ErrBadArgument, "--"+name+" 不是枚举值: "+s)
		}
		msg.Set(fd, protoreflect.ValueOfEnum(desc.Number()))
	case protoreflect.FloatKind:
		f, err := asFloat(v, 32)
		if err != nil {
			return types.E(types.ErrBadArgument, "--"+name+" 需要数字")
		}
		// float32 溢出会变成 +Inf 发出去（对端只看到"无穷大"），与越界整数同一类静默改值。
		if math.Abs(f) > math.MaxFloat32 {
			return types.E(types.ErrBadArgument, "--"+name+" 超出 float32 范围: "+strconv.FormatFloat(f, 'g', -1, 64)+
				"（该字段请用 --request，或改 proto 用 double）")
		}
		msg.Set(fd, protoreflect.ValueOfFloat32(float32(f)))
	case protoreflect.DoubleKind:
		f, err := asFloat(v, 64)
		if err != nil {
			return types.E(types.ErrBadArgument, "--"+name+" 需要数字")
		}
		msg.Set(fd, protoreflect.ValueOfFloat64(f))
	default:
		n, err := asInt(v)
		if err != nil {
			return types.E(types.ErrBadArgument, "--"+name+" 需要整数")
		}
		// 范围检查不是洁癖：`--small 5000000000` 落到 int32 会**静默**变成 705032704，
		// `--big -1` 落到 uint64 会变成 18446744073709551615。两者都能成功发出、对端正常回话，
		// 调用方只会发现自己"填对了却查不到东西"。所以越界一律 BAD_ARGUMENT（ADR-129）。
		switch fd.Kind() {
		case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
			if n < math.MinInt32 || n > math.MaxInt32 {
				return types.E(types.ErrBadArgument, "--"+name+" 超出 int32 范围（-2147483648..2147483647）: "+
					strconv.FormatInt(n, 10)+"（flag 层无法精确表达则该字段请用 --request）")
			}
			msg.Set(fd, protoreflect.ValueOfInt32(int32(n)))
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
			msg.Set(fd, protoreflect.ValueOfInt64(n))
		case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
			if n < 0 || n > math.MaxUint32 {
				return types.E(types.ErrBadArgument, "--"+name+" 超出 uint32 范围（0..4294967295）: "+
					strconv.FormatInt(n, 10)+"（该字段请用 --request）")
			}
			msg.Set(fd, protoreflect.ValueOfUint32(uint32(n)))
		case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			if n < 0 {
				return types.E(types.ErrBadArgument, "--"+name+" 是 uint64，不能为负: "+
					strconv.FormatInt(n, 10)+"（> 2^63-1 的值 flag 表达不了，该字段请用 --request）")
			}
			msg.Set(fd, protoreflect.ValueOfUint64(uint64(n)))
		default:
			return types.E(types.ErrBadArgument, "--"+name+" 的类型 "+fd.Kind().String()+" 不能由 flag 表达，请用 --request")
		}
	}
	return nil
}

func asInt(v any) (int64, error) {
	switch t := v.(type) {
	case int:
		return int64(t), nil
	case int64:
		return t, nil
	case float64:
		// 从 JSON 来的数字都是 float64：非整数与越界都要挡住。不挡的话
		// float64(9223372036854775807) 会因四舍五入进位成 2^63 → int64 溢出成 MinInt64，
		// 调用方看到的是"我给了个大数、对端收到个负数"（这正是本轮复核要消灭的那类静默改值）。
		if t != math.Trunc(t) {
			return 0, fmt.Errorf("不是整数: %v", t)
		}
		if t >= 9223372036854775808.0 || t < -9223372036854775808.0 {
			return 0, fmt.Errorf("超出 int64 范围: %v", t)
		}
		return int64(t), nil
	case json.Number:
		return t.Int64()
	case string:
		return strconv.ParseInt(strings.TrimSpace(t), 10, 64)
	}
	return 0, fmt.Errorf("不是整数: %T", v)
}

func asFloat(v any, bits int) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case int:
		return float64(t), nil
	case int64:
		return float64(t), nil
	case json.Number:
		return t.Float64()
	case string:
		return strconv.ParseFloat(strings.TrimSpace(t), bits)
	}
	return 0, fmt.Errorf("不是数字: %T", v)
}

func asBool(v any) (bool, error) {
	switch t := v.(type) {
	case bool:
		return t, nil
	case string:
		return strconv.ParseBool(strings.TrimSpace(t))
	}
	return false, fmt.Errorf("不是布尔: %T", v)
}

// ---- metadata ----

func metadataFromConfig(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, types.E(types.ErrBadArgument, "metadata 不是合法 JSON: "+err.Error())
	}
	return metadataFromAny(v)
}

func metadataFromAny(v any) (map[string]string, error) {
	out := map[string]string{}
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return out, nil
	}
	for k, raw := range obj {
		key := strings.ToLower(k) // gRPC metadata 键必须小写
		if key == "" {
			return nil, types.E(types.ErrBadArgument, "metadata 键不能为空")
		}
		for _, r := range key {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			default:
				return nil, types.E(types.ErrBadArgument, "metadata 键只允许 [a-z0-9-_.]: "+k)
			}
		}
		s, err := scalarString(raw)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "metadata."+k+": "+err.Error())
		}
		if key == "authorization" || key == "cookie" {
			// 凭据类 metadata 不进 result 回显（I4）；这里只校验形状，值照发。
			out[key] = s
			continue
		}
		out[key] = s
	}
	return out, nil
}

func scalarString(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	case int:
		return strconv.Itoa(t), nil
	case int64:
		return strconv.FormatInt(t, 10), nil
	}
	return "", fmt.Errorf("只接受字符串/数字/布尔（拿到 %T）", v)
}

// mergeMD 合并 header 与 trailer：同名多值以 ", " 连接（与 http 的 flatHeaders 同口径）。
func mergeMD(hdr, trl metadata.MD) map[string]string {
	out := map[string]string{}
	for _, md := range []metadata.MD{hdr, trl} {
		for k, vs := range md {
			key := strings.ToLower(k)
			joined := strings.Join(vs, ", ")
			if prev, ok := out[key]; ok && prev != "" {
				out[key] = prev + ", " + joined
				continue
			}
			out[key] = joined
		}
	}
	return out
}

// redact 把凭据明文替换为 ***（I4 的唯一例外）。
func (in *instance) redact(s string) string {
	for _, secret := range in.secrets {
		if len(secret) < 3 {
			continue
		}
		s = strings.ReplaceAll(s, secret, "***")
	}
	return s
}
