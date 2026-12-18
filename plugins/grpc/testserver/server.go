// testserver 是一个**手搓描述符**的 echo gRPC 服务，只服务于本插件的测试与验收。
//
// 为什么不用 protoc 生成：CI 里没有 protoc，而"为了测一个插件先装一整套编译链"会把
// 门禁的启动成本抬起来（ADR-048 的脚手架同理）。手搓 FileDescriptorProto 反而更诚实：
// 它把"插件到底依赖描述符里的哪些东西"钉在测试代码里——服务、一元方法、流式方法、
// 嵌套消息、repeated 字段各一处，缺一样测试就先红。
package testserver

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// FileName 是描述符里的文件名（也是反射返回的 FileByFilename 键）。
const FileName = "echo/v1/echo.proto"

var registerOnce sync.Once

// DescriptorFile 构造描述符（不注册进全局表）。
func DescriptorFile() *descriptorpb.FileDescriptorProto {
	str := func(s string) *string { return &s }
	i32 := func(n int32) *int32 { return &n }
	field := func(name string, num int32, typ descriptorpb.FieldDescriptorProto_Type, repeated bool, typeName string) *descriptorpb.FieldDescriptorProto {
		label := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
		if repeated {
			label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED
		}
		f := &descriptorpb.FieldDescriptorProto{
			Name:   str(name),
			Number: i32(num),
			Label:  label.Enum(),
			Type:   typ.Enum(),
		}
		if typeName != "" {
			f.TypeName = str(typeName)
		}
		return f
	}
	return &descriptorpb.FileDescriptorProto{
		Name:    str(FileName),
		Package: str("echo.v1"),
		Syntax:  str("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: str("Inner"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("tag", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, false, ""),
				},
			},
			{
				Name: str("SayRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("name", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, false, ""),
					field("count", 2, descriptorpb.FieldDescriptorProto_TYPE_INT32, false, ""),
					field("nested", 3, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, false, ".echo.v1.Inner"),
					field("tags", 4, descriptorpb.FieldDescriptorProto_TYPE_STRING, true, ""),
					field("ratio", 5, descriptorpb.FieldDescriptorProto_TYPE_DOUBLE, false, ""),
					field("debug", 6, descriptorpb.FieldDescriptorProto_TYPE_BOOL, false, ""),
				},
			},
			{
				Name: str("SayResponse"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("text", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, false, ""),
					field("count", 2, descriptorpb.FieldDescriptorProto_TYPE_INT32, false, ""),
				},
			},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{
			{
				Name: str("Echo"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{Name: str("Say"), InputType: str(".echo.v1.SayRequest"), OutputType: str(".echo.v1.SayResponse")},
					{Name: str("Fail"), InputType: str(".echo.v1.SayRequest"), OutputType: str(".echo.v1.SayResponse")},
					{
						Name:            str("Watch"),
						InputType:       str(".echo.v1.SayRequest"),
						OutputType:      str(".echo.v1.SayResponse"),
						ServerStreaming: proto.Bool(true),
					},
				},
			},
		},
	}
}

// Server 是跑起来之后的句柄。
type Server struct {
	Addr string
	stop func()
}

// Close 停掉服务。
func (s *Server) Close() { s.stop() }

// Start 在随机端口起服务（含反射）。
func Start() (*Server, error) { return StartOn("127.0.0.1:0") }

// StartOn 在指定地址起服务（含反射）。
func StartOn(addr string) (*Server, error) {
	registerOnce.Do(func() {
		fd, err := protodesc.NewFile(DescriptorFile(), nil)
		if err != nil {
			panic("testserver: 描述符自洽性失败: " + err.Error())
		}
		if err := protoregistry.GlobalFiles.RegisterFile(fd); err != nil {
			panic("testserver: 注册描述符失败: " + err.Error())
		}
	})

	fd, err := protoregistry.GlobalFiles.FindFileByPath(FileName)
	if err != nil {
		return nil, err
	}
	svc := fd.Services().ByName("Echo")
	inDesc, outDesc := svc.Methods().ByName("Say").Input(), svc.Methods().ByName("Say").Output()

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := grpc.NewServer()

	unary := func(fn func(ctx context.Context, in *dynamicpb.Message) (*dynamicpb.Message, error)) func(
		any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
		return func(_ any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			in := dynamicpb.NewMessage(inDesc)
			if err := dec(in); err != nil {
				return nil, err
			}
			if interceptor == nil {
				return fn(ctx, in)
			}
			info := &grpc.UnaryServerInfo{Server: nil, FullMethod: "/echo.v1.Echo/Say"}
			return interceptor(ctx, in, info, func(ctx context.Context, req any) (any, error) {
				return fn(ctx, req.(*dynamicpb.Message))
			})
		}
	}

	desc := &grpc.ServiceDesc{
		ServiceName: "echo.v1.Echo",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			{
				MethodName: "Say",
				Handler: unary(func(ctx context.Context, in *dynamicpb.Message) (*dynamicpb.Message, error) {
					_ = grpc.SetHeader(ctx, metadata.Pairs("x-server", "loom-test"))
					return echo(ctx, inDesc, outDesc, in), nil
				}),
			},
			{
				MethodName: "Fail",
				Handler: unary(func(ctx context.Context, in *dynamicpb.Message) (*dynamicpb.Message, error) {
					_ = grpc.SetTrailer(ctx, metadata.Pairs("x-fail", "not-found"))
					return nil, status.Error(codes.NotFound, "no such echo: "+in.Get(inDesc.Fields().ByName("name")).String())
				}),
			},
		},
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "Watch",
				ServerStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					return status.Error(codes.Unimplemented, "testserver: Watch 只用来验证声明期跳过")
				},
			},
		},
		Metadata: FileName,
	}
	srv.RegisterService(desc, struct{}{})
	reflection.Register(srv)

	go func() { _ = srv.Serve(lis) }()
	return &Server{Addr: lis.Addr().String(), stop: srv.Stop}, nil
}

// echo 把输入拼成输出：text = "hi <name>|<tags 用逗号连>|<nested.tag>|<ratio>|<debug>"。
//
// 一列拼全是有意的：一次往返就能验证"flag 有没有真的进到消息里"，
// 而不用为每个字段各发一次请求（验收脚本里那 30 多条断言已经够长了）。
func echo(ctx context.Context, inDesc, outDesc protoreflect.MessageDescriptor, in *dynamicpb.Message) *dynamicpb.Message {
	name := in.Get(inDesc.Fields().ByName("name")).String()
	tags := in.Get(inDesc.Fields().ByName("tags")).List()
	var tagStrs []string
	for i := 0; i < tags.Len(); i++ {
		tagStrs = append(tagStrs, tags.Get(i).String())
	}
	nested := in.Get(inDesc.Fields().ByName("nested")).Message()
	nestedTag := ""
	if nested.IsValid() && nested.Has(nested.Descriptor().Fields().ByName("tag")) {
		nestedTag = nested.Get(nested.Descriptor().Fields().ByName("tag")).String()
	}
	ratio := in.Get(inDesc.Fields().ByName("ratio")).Float()
	debug := in.Get(inDesc.Fields().ByName("debug")).Bool()

	// metadata 也进 text：一次往返就能证明 --metadata 真的到了线上（而不是只写进了本地结构体）。
	cli := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vs := md.Get("x-cli"); len(vs) > 0 {
			cli = vs[0]
		}
	}

	out := dynamicpb.NewMessage(outDesc)
	out.Set(outDesc.Fields().ByName("text"), protoreflect.ValueOfString(fmt.Sprintf(
		"hi %s|%s|%s|%g|%t|%s", name, strings.Join(tagStrs, ","), nestedTag, ratio, debug, cli)))
	out.Set(outDesc.Fields().ByName("count"), protoreflect.ValueOfInt32(int32(in.Get(inDesc.Fields().ByName("count")).Int())))
	return out
}
