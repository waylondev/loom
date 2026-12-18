// 描述符集的读写与索引（ADR-128）。
//
// gRPC 的"spec"是一份 **FileDescriptorSet**：服务端反射能直接给，`protoc
// --descriptor_set_out` 也能给。它是这份插件唯一的协议事实源——声明（能力名、入参）
// 由它投影出来，调用期的请求/响应消息也由它还原来构造。
//
// 刻意**不**做 .proto 文本解析：那等于在插件里重新实现半个 protoc（import 解析、
// 选项、扩展、well-known types 的隐式导入……）。要么反射，要么描述符集，两条路都
// 只依赖 protobuf 官方库（ADR-128「被否决方案」）。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/waylondev/loom/sdk/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// descriptorIndex 是一份描述符集的索引。
//
// File 是**绝对路径**：它会原样抄进 `instance.config.spec`，而那个值在插件进程里按
// cwd 解析——相对路径意味着"换个目录敲命令就找不到描述符集"（ADR-126 同一条）。
type descriptorIndex struct {
	File   string
	SHA256 string
	Set    *descriptorpb.FileDescriptorSet
	Files  *protoregistry.Files
}

// canonicalSet 把描述符集规范成**字节稳定**的形态：按文件名排序 + 去重 + 确定性编码。
//
// 为什么必须做：摘要要能当"声明与事实源是否同一份"的判据。反射回来的文件顺序由服务端
// 决定，同一套服务两次反射的顺序未必一致——不规范化的话摘要会随机漂移，漂移检测就变成
// 假警报（与 ADR-121 的"归因错"是同一类伤害）。
func canonicalSet(fdps []*descriptorpb.FileDescriptorProto) ([]byte, []*descriptorpb.FileDescriptorProto, error) {
	byName := make(map[string]*descriptorpb.FileDescriptorProto, len(fdps))
	for _, f := range fdps {
		if f.GetName() == "" {
			return nil, nil, types.E(types.ErrGeneric, "描述符集里有 name 为空的 FileDescriptorProto")
		}
		byName[f.GetName()] = f
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	set := &descriptorpb.FileDescriptorSet{}
	for _, n := range names {
		set.File = append(set.File, byName[n])
	}
	// Deterministic=true 只保证 map 字段的键序；这里没有任何 map 字段，
	// 但显式写上，避免将来描述符里出现 options 扩展时又变成随机摘要。
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(set)
	if err != nil {
		return nil, nil, types.E(types.ErrGeneric, "描述符集编码失败: "+err.Error())
	}
	return raw, set.File, nil
}

// sumSHA 返回描述符集的规范摘要（hex，小写）。
func sumSHA(raw []byte) string {
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

// loadDescriptorSet 读一份描述符集并建索引。
func loadDescriptorSet(path string) (*descriptorIndex, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, "描述符集路径无法解析: "+err.Error())
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error()) // 原文透传（I4）
	}
	idx, err := indexFromSetBytes(raw)
	if err != nil {
		return nil, err
	}
	idx.File = abs
	return idx, nil
}

// indexFromSetBytes 从描述符集字节建索引（测试与文件两条路共用）。
func indexFromSetBytes(raw []byte) (*descriptorIndex, error) {
	set := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(raw, set); err != nil {
		return nil, types.E(types.ErrConnectFailed,
			"不是合法的 FileDescriptorSet（先用 protoc --include_imports --descriptor_set_out 生成）: "+err.Error())
	}
	canon, files, err := canonicalSet(set.File)
	if err != nil {
		return nil, err
	}
	registry, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: files})
	if err != nil {
		return nil, types.E(types.ErrConnectFailed,
			"描述符集自身不自洽（缺少依赖或类型冲突）: "+err.Error())
	}
	return &descriptorIndex{
		SHA256: sumSHA(canon),
		Set:    &descriptorpb.FileDescriptorSet{File: files},
		Files:  registry,
	}, nil
}

// method 按全名查一元方法。接受三种写法：`pkg.Svc/Method`、`/pkg.Svc/Method`、`pkg.Svc.Method`。
//
// 为什么要宽松：agent 从日志里抄到的多半是 `pkg.Svc/Method`，从 .proto 里读到的是
// `pkg.Svc.Method`。两者指同一个方法，让调用方为了一个分隔符重试一次没有价值。
func (di *descriptorIndex) method(full string) (protoreflect.MethodDescriptor, error) {
	name := strings.TrimSpace(full)
	name = strings.TrimPrefix(name, "/")
	name = strings.ReplaceAll(name, "/", ".")
	if name == "" {
		return nil, types.E(types.ErrBadArgument, "缺少 method（形如 pkg.Service/Method 或 pkg.Service.Method）")
	}
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return nil, types.E(types.ErrBadArgument, "method 必须是 pkg.Service.Method 形态: "+full)
	}
	svcName, methodName := name[:i], name[i+1:]

	d, err := di.Files.FindDescriptorByName(protoreflect.FullName(svcName))
	if err != nil {
		return nil, types.E(types.ErrServiceNotAvailable,
			fmt.Sprintf("描述符集里没有服务 %q（当前描述符集有 %d 个文件；重新生成 spec 或检查 --target 是否指对了服务）",
				svcName, len(di.Set.File)))
	}
	svc, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, types.E(types.ErrBadArgument, svcName+" 不是服务（描述符类型不符）")
	}
	md := svc.Methods().ByName(protoreflect.Name(methodName))
	if md == nil {
		have := make([]string, 0, svc.Methods().Len())
		for k := 0; k < svc.Methods().Len(); k++ {
			have = append(have, string(svc.Methods().Get(k).Name()))
		}
		sort.Strings(have)
		return nil, types.E(types.ErrServiceNotAvailable,
			fmt.Sprintf("服务 %s 没有方法 %q（有: %s）", svcName, methodName, strings.Join(have, ", ")))
	}
	return md, nil
}

// fullMethod 返回 gRPC 传输层要的 `/pkg.Svc/Method` 形态。
func fullMethod(md protoreflect.MethodDescriptor) string {
	return "/" + string(md.Parent().FullName()) + "/" + string(md.Name())
}

// capabilityMethods 返回"能力名 → 方法"索引（Connect 期建一次，调用期只查表）。
//
// 命名规则与 buildDeclaration 共用 capabilityName：两处必须永远一致，否则声明出来的
// 能力在调用期查不到（会退化成 SERVICE_NOT_AVAILABLE，看起来像"插件没实现"）。
func (di *descriptorIndex) capabilityMethods() map[string]protoreflect.MethodDescriptor {
	out := map[string]protoreflect.MethodDescriptor{}
	for _, fdp := range di.Set.File {
		fd, err := di.Files.FindFileByPath(fdp.GetName())
		if err != nil {
			continue
		}
		svcs := fd.Services()
		for i := 0; i < svcs.Len(); i++ {
			svc := svcs.Get(i)
			if skipService(string(svc.FullName())) {
				continue
			}
			methods := svc.Methods()
			for j := 0; j < methods.Len(); j++ {
				md := methods.Get(j)
				// 只排除客户端流/双向流；服务端流能力化（有界采集，见 transport.callStream）。
				if md.IsStreamingClient() {
					continue
				}
				cap := "grpc." + capabilityName(string(fd.Package()), string(svc.Name()), string(md.Name()))
				out[cap] = md
			}
		}
	}
	return out
}
