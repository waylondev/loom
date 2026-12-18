// 服务反射客户端（gRPC Server Reflection，v1 优先、v1alpha 兜底）。
//
// 为什么要兼容两代协议：v1 是 2023 年才进规范，很多在跑的组件（含一批 Java/Go 老版本）
// 只实现了 v1alpha。只做 v1 的话，"接不上一个老服务"会被误诊成"这个服务不支持反射"。
// 判定方式不是猜版本，而是**真发一次 ListServices 看错误码**：Unimplemented 才降级，
// 其它错误（Unauthorized、Unavailable）立即报出原文——降级掩盖不了认证问题。
package main

import (
	"context"
	"fmt"

	"github.com/waylondev/loom/sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	pbv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	pbva "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// dialReflection 建一条可用的反射会话。
func dialReflection(ctx context.Context, conn *grpc.ClientConn) (reflClient, error) {
	// v1 的失败原因要留着：连不上时两代都建不成流，只报"v1alpha 建流失败"会让人以为
	// 服务端只支持老协议——真正的原因（拒绝连接/证书/认证）反而被藏起来。
	var v1err error
	if stream, err := pbv1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx); err == nil {
		r := &reflV1{stream: stream}
		if _, lerr := r.listServices(); lerr == nil {
			return r, nil
		} else if status.Code(lerr) != codes.Unimplemented {
			return nil, reflectErr("gRPC 反射（v1）失败", lerr)
		} else {
			v1err = lerr
		}
		_ = stream.CloseSend()
	} else {
		v1err = err
	}

	stream, err := pbva.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, reflectErr("gRPC 反射（v1 与 v1alpha 都没建成流；v1 的错误: "+v1err.Error()+"）", err)
	}
	r := &reflV1alpha{stream: stream}
	if _, lerr := r.listServices(); lerr != nil {
		if v1err != nil {
			return nil, reflectErr("gRPC 反射不可用（v1 与 v1alpha 都被拒；v1 的错误: "+v1err.Error()+"）", lerr)
		}
		return nil, reflectErr("gRPC 反射不可用（v1 与 v1alpha 都被拒）", lerr)
	}
	return r, nil
}

// reflectErr 把反射失败翻成 loom 的错误码：
// 未实现 → SERVICE_NOT_AVAILABLE（"这个服务没开反射"），其余 → CONNECT_FAILED + 原文。
func reflectErr(what string, err error) error {
	msg := what + ": " + err.Error()
	if status.Code(err) == codes.Unimplemented {
		return types.E(types.ErrServiceNotAvailable,
			msg+"（服务没开反射；改用 --file <descriptorset.pb>，由 protoc --include_imports --descriptor_set_out 生成）")
	}
	return types.E(types.ErrConnectFailed, msg)
}

// ---- v1 ----

type reflV1 struct {
	stream pbv1.ServerReflection_ServerReflectionInfoClient
}

func (r *reflV1) Close() { _ = r.stream.CloseSend() }

func (r *reflV1) ask(req *pbv1.ServerReflectionRequest) (*pbv1.ServerReflectionResponse, error) {
	if err := r.stream.Send(req); err != nil {
		return nil, err
	}
	return r.stream.Recv()
}

func (r *reflV1) listServices() ([]string, error) {
	resp, err := r.ask(&pbv1.ServerReflectionRequest{
		MessageRequest: &pbv1.ServerReflectionRequest_ListServices{ListServices: "*"},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	var out []string
	for _, s := range resp.GetListServicesResponse().GetService() {
		out = append(out, s.GetName())
	}
	return out, nil
}

func (r *reflV1) fileContainingSymbol(sym string) (*descriptorpb.FileDescriptorProto, error) {
	resp, err := r.ask(&pbv1.ServerReflectionRequest{
		MessageRequest: &pbv1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: sym},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	return firstFDP(resp.GetFileDescriptorResponse().GetFileDescriptorProto(), sym)
}

func (r *reflV1) fileByName(name string) (*descriptorpb.FileDescriptorProto, error) {
	resp, err := r.ask(&pbv1.ServerReflectionRequest{
		MessageRequest: &pbv1.ServerReflectionRequest_FileByFilename{FileByFilename: name},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	return firstFDP(resp.GetFileDescriptorResponse().GetFileDescriptorProto(), name)
}

// ---- v1alpha ----

type reflV1alpha struct {
	stream pbva.ServerReflection_ServerReflectionInfoClient
}

func (r *reflV1alpha) Close() { _ = r.stream.CloseSend() }

func (r *reflV1alpha) ask(req *pbva.ServerReflectionRequest) (*pbva.ServerReflectionResponse, error) {
	if err := r.stream.Send(req); err != nil {
		return nil, err
	}
	return r.stream.Recv()
}

func (r *reflV1alpha) listServices() ([]string, error) {
	resp, err := r.ask(&pbva.ServerReflectionRequest{
		MessageRequest: &pbva.ServerReflectionRequest_ListServices{ListServices: "*"},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	var out []string
	for _, s := range resp.GetListServicesResponse().GetService() {
		out = append(out, s.GetName())
	}
	return out, nil
}

func (r *reflV1alpha) fileContainingSymbol(sym string) (*descriptorpb.FileDescriptorProto, error) {
	resp, err := r.ask(&pbva.ServerReflectionRequest{
		MessageRequest: &pbva.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: sym},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	return firstFDP(resp.GetFileDescriptorResponse().GetFileDescriptorProto(), sym)
}

func (r *reflV1alpha) fileByName(name string) (*descriptorpb.FileDescriptorProto, error) {
	resp, err := r.ask(&pbva.ServerReflectionRequest{
		MessageRequest: &pbva.ServerReflectionRequest_FileByFilename{FileByFilename: name},
	})
	if err != nil {
		return nil, err
	}
	if e := resp.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.GetErrorCode()), e.GetErrorMessage())
	}
	return firstFDP(resp.GetFileDescriptorResponse().GetFileDescriptorProto(), name)
}

// firstFDP 解出响应里的第一个 FileDescriptorProto。
//
// 反射允许一次返回多个文件（含依赖），但我们按名字逐个追依赖（collect），
// 所以只要主文件；多个时取第一个，并在为空时报错——静默返回 nil 会让上层
// 得到一份"没有服务"的描述符集（看起来像"服务没方法"）。
func firstFDP(raw [][]byte, want string) (*descriptorpb.FileDescriptorProto, error) {
	if len(raw) == 0 {
		return nil, types.E(types.ErrServiceNotAvailable, "反射返回了空的 FileDescriptorResponse: "+want)
	}
	fdp := &descriptorpb.FileDescriptorProto{}
	if err := proto.Unmarshal(raw[0], fdp); err != nil {
		return nil, types.E(types.ErrConnectFailed, fmt.Sprintf("反射返回的描述符无法解析（%s）: %v", want, err))
	}
	return fdp, nil
}
