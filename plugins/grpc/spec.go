// spec 子命令：把一份描述符集（反射或 .pb）投影成**能力声明**（ADR-128）。
//
// 与 http 插件的 `spec` 是同一件事的两份实现：宿主不认识 gRPC，也不认识 OpenAPI；
// 它只认 `capabilities` 这份数据。所以"接入一个新协议"的成本落在插件里、而不是宿主里，
// 这就是 ADR-041/125 的兑现方式——第二次做同一件事时，宿主零改动。
//
//	loom-plugin-grpc-raw spec --target 127.0.0.1:50051 --out echo.pb
//	loom-plugin-grpc-raw spec --file echo.pb                 # 同一份事实源，不重连
//
// 退出码：0 成功；2 参数/解析/连接错误（与宿主 BAD_ARGUMENT 对齐，脚本可分支）。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/waylondev/loom/sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// genericProps 是每个派生能力都会挂上的通用旋钮：同名 proto 字段会被它盖掉
// （静默丢参），所以声明期必须拒绝（ADR-126 的同一条理由）。
var genericProps = map[string]string{
	"request":  "--request（整条请求消息的 JSON）",
	"metadata": "--metadata（附加 gRPC metadata）",
}

// skipService 判定"这是反射自带的基础设施服务，不是用户的业务面"。
//
// 不滤掉的话，`spec` 会给 `grpc.reflection.v1.ServerReflection` 也造一堆能力：
// 它们确实在服务端注册着，但对使用者只有噪音（而且流式的那个会落进 skipped 干扰读数）。
// 只滤这两代反射服务名本身，health checking 之类**不滤**——那可能是使用者真想要的探针。
func skipService(name string) bool {
	switch name {
	case "grpc.reflection.v1.ServerReflection", "grpc.reflection.v1alpha.ServerReflection":
		return true
	}
	return false
}

// declaration 是 `spec` 子命令的输出。字段名与 http 插件**逐字一致**
// （`spec_file` / `spec_sha256` / `capabilities` / `instance_config`）：
// 两个插件喂给宿主的是同一份形状，生成脚本与文档不用记两套。
type declaration struct {
	SpecFile       string                    `json:"spec_file"`
	SpecSHA256     string                    `json:"spec_sha256"`
	Capabilities   map[string]capabilityDecl `json:"capabilities"`
	InstanceConfig map[string]string         `json:"instance_config"`
	// Skipped 列出"看见但不声明"的方法（流式）。不静默跳过：声明面少一个方法时，
	// 使用者必须能分辨"服务没这个方法"与"这个插件只做一元调用"。
	Skipped []skippedMethod `json:"skipped,omitempty"`
}

type capabilityDecl struct {
	Input  map[string]any `json:"input,omitempty"`
	Output map[string]any `json:"output,omitempty"`
	Write  bool           `json:"write,omitempty"`
}

type skippedMethod struct {
	Method string `json:"method"`
	Reason string `json:"reason"`
}

// scalarFlag 是一个可展开成 flag 的顶层标量字段。
type scalarFlag struct {
	Field string // proto 字段名（snake），调用期按它回填
	Flag  string // 命令行 flag（kebab）
	Type  string // JSON Schema 类型
	Desc  string
	Enum  bool
}

// capabilityName 把 `pkg.Service.Method` 归一成能力名后半段（`[a-z0-9_-]`）。
//
// 包名点全变下划线：`echo.Echo.Say` → `echo_echo_say`。看着啰嗦，但它是**唯一**
// 不会与别的服务撞车的写法（`a.b.C` 与 `a_b.C` 若只取服务+方法就会撞）。
func capabilityName(pkg, service, method string) string {
	raw := method
	if pkg != "" {
		raw = pkg + "_" + service + "_" + method
	} else {
		raw = service + "_" + method
	}
	var b strings.Builder
	prevUnderscore := false
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevUnderscore = false
		case r == '_' || r == '-':
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
		default:
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
		}
	}
	return strings.Trim(b.String(), "_")
}

// kebab 把 proto 字段名转成 flag 名（`page_size` → `page-size`，与仓库既有 flag 风格一致）。
func kebab(s string) string { return strings.ReplaceAll(s, "_", "-") }

// fieldFlag 决定一个字段能不能展开成 flag。
//
// 只展开**顶层标量**：字符串/整数/浮点/布尔/字节/枚举。message、repeated、map、group
// 一律走 `--request`——把嵌套结构摊平成 flag 等于替用户决定"这个字段该是个 flag"，
// 而且一旦摊平就再也表达不了"我要发一个空子消息"（ADR-125 拒绝过同一件事）。
func fieldFlag(fd protoreflect.FieldDescriptor) (scalarFlag, bool) {
	if fd.IsMap() || fd.IsList() || fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
		return scalarFlag{}, false
	}
	sf := scalarFlag{Field: string(fd.Name()), Flag: kebab(string(fd.Name()))}
	switch fd.Kind() {
	case protoreflect.StringKind:
		sf.Type, sf.Desc = "string", "string 字段 "+sf.Field
	case protoreflect.BytesKind:
		sf.Type, sf.Desc = "string", "bytes 字段 "+sf.Field+"（base64）"
	case protoreflect.BoolKind:
		sf.Type, sf.Desc = "boolean", "bool 字段 "+sf.Field
	case protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Sint32Kind, protoreflect.Sint64Kind,
		protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.Fixed32Kind, protoreflect.Fixed64Kind,
		protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind:
		sf.Type, sf.Desc = "integer", "整数字段 "+sf.Field
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		sf.Type, sf.Desc = "number", "浮点字段 "+sf.Field
	case protoreflect.EnumKind:
		sf.Type, sf.Desc = "string", "枚举字段 "+sf.Field+"（写枚举名，如 \"ACTIVE\"）"
		sf.Enum = true
	default:
		return scalarFlag{}, false
	}
	return sf, true
}

// buildDeclaration 把描述符集投影成能力声明。
func buildDeclaration(di *descriptorIndex) (declaration, error) {
	d := declaration{
		SpecFile:       di.File,
		SpecSHA256:     di.SHA256,
		Capabilities:   map[string]capabilityDecl{},
		InstanceConfig: map[string]string{"spec": di.File, "spec_sha256": di.SHA256},
	}
	var outSchema map[string]any
	_ = json.Unmarshal(grpcOutputSchema, &outSchema)

	// 文件顺序取规范顺序（canonicalSet 已排序），所以同一份输入永远得到同一份声明。
	for _, fdp := range di.Set.File {
		fd, err := di.Files.FindFileByPath(fdp.GetName())
		if err != nil {
			return d, types.E(types.ErrGeneric, "描述符集内部不一致: "+err.Error())
		}
		svcs := fd.Services()
		for i := 0; i < svcs.Len(); i++ {
			svc := svcs.Get(i)
			methods := svc.Methods()
			if skipService(string(svc.FullName())) {
				continue
			}
			for j := 0; j < methods.Len(); j++ {
				md := methods.Get(j)
				if md.IsStreamingClient() || md.IsStreamingServer() {
					d.Skipped = append(d.Skipped, skippedMethod{
						Method: string(svc.FullName()) + "." + string(md.Name()),
						Reason: "流式方法不在本驱动的一元能力模型里（一次调用一次响应）",
					})
					continue
				}
				if skipService(string(svc.FullName())) {
					continue
				}
				cap := "grpc." + capabilityName(string(fd.Package()), string(svc.Name()), string(md.Name()))
				if _, dup := d.Capabilities[cap]; dup {
					return d, types.E(types.ErrBadArgument, fmt.Sprintf(
						"两个方法归一后都叫 %q（%s.%s 与另一个）；能力名只有一个，请改 proto 里的服务/方法名",
						cap, svc.FullName(), md.Name()))
				}

				props := map[string]any{}
				seenFlag := map[string]string{}
				fields := md.Input().Fields()
				for k := 0; k < fields.Len(); k++ {
					sf, ok := fieldFlag(fields.Get(k))
					if !ok {
						continue
					}
					if why, dup := genericProps[sf.Flag]; dup {
						return d, types.E(types.ErrBadArgument, fmt.Sprintf(
							"%s: 字段 %q 的 flag 与通用旋钮 %s 冲突；请改 proto 字段名", cap, sf.Field, why))
					}
					if prev, dup := seenFlag[sf.Flag]; dup {
						return d, types.E(types.ErrBadArgument, fmt.Sprintf(
							"%s: 字段 %q 与 %q 归一后都是 flag --%s；命令行只有一个，请改字段名",
							cap, sf.Field, prev, sf.Flag))
					}
					seenFlag[sf.Flag] = sf.Field
					props[sf.Flag] = map[string]any{"type": sf.Type, "description": sf.Desc}
				}
				props["request"] = map[string]any{
					"type":        "string",
					"description": "整条请求消息的 JSON（protojson 形态，字段名用 proto 原名）；与具名字段 flag 互斥",
				}
				props["metadata"] = map[string]any{
					"type":        "object",
					"description": "附加 gRPC metadata（字符串键值；值会原样进 header）",
				}
				d.Capabilities[cap] = capabilityDecl{
					Input: map[string]any{
						"type":                 "object",
						"properties":           props,
						"additionalProperties": false,
					},
					Output: outSchema,
					// gRPC 没有 HTTP 那样的 GET/POST 语义，审计分类只能**保守**取写：
					// 猜"这个方法看起来像读"就是把审计凭据建立在名字上。要精确分类，
					// 在实例声明里手写 write:false 覆盖（config 的声明面支持）。
					Write: true,
				}
			}
		}
	}
	if len(d.Capabilities) == 0 && len(d.Skipped) == 0 {
		return d, types.E(types.ErrServiceNotAvailable,
			"描述符集里没有任何服务方法——反射拿到的可能是空集，或 --target 指到了没有注册服务的进程")
	}
	return d, nil
}

// ---- 反射 ----

// reflClient 是 v1 / v1alpha 两种反射协议的公共面。
type reflClient interface {
	fileContainingSymbol(sym string) (*descriptorpb.FileDescriptorProto, error)
	fileByName(name string) (*descriptorpb.FileDescriptorProto, error)
	listServices() ([]string, error)
	Close()
}

// collect 从反射里把所有相关文件抓全（服务 → 其文件 → 递归依赖）。
//
// 依赖取不到时先看本进程的全局注册表（well-known types 一定在里面），再报错：
// 少了依赖 protodesc 建不出 File，声明就成了空话。
func collect(rc reflClient) ([]*descriptorpb.FileDescriptorProto, error) {
	services, err := rc.listServices()
	if err != nil {
		return nil, err
	}
	files := map[string]*descriptorpb.FileDescriptorProto{}
	var queue []string
	add := func(fdp *descriptorpb.FileDescriptorProto) {
		if fdp == nil || files[fdp.GetName()] != nil {
			return
		}
		files[fdp.GetName()] = fdp
		queue = append(queue, fdp.GetDependency()...)
	}
	for _, s := range services {
		fdp, err := rc.fileContainingSymbol(s)
		if err != nil {
			return nil, err
		}
		add(fdp)
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if files[name] != nil {
			continue
		}
		fdp, err := rc.fileByName(name)
		if err != nil {
			// 本地注册表兜底（well-known types）
			if fd, lerr := protoregistry.GlobalFiles.FindFileByPath(name); lerr == nil {
				add(protodesc.ToFileDescriptorProto(fd))
				continue
			}
			return nil, err
		}
		add(fdp)
	}
	out := make([]*descriptorpb.FileDescriptorProto, 0, len(files))
	for _, f := range files {
		out = append(out, f)
	}
	return out, nil
}

// runSpec 实现 `spec` 子命令。
func runSpec(args []string) int {
	fs := flag.NewFlagSet("spec", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	target := fs.String("target", "", "服务端地址 host:port（走服务反射，零配置）")
	file := fs.String("file", "", "已有的 FileDescriptorSet（.pb/.bin）；与 --target 二选一")
	out := fs.String("out", "", "把规范化后的描述符集写到这个路径（默认按 target/文件名推导，写在当前目录）")
	tlsOn := fs.Bool("tls", false, "反射连接走 TLS（系统根证书）")
	caFile := fs.String("ca-file", "", "反射连接的私有 CA（PEM）")
	asYAML := fs.Bool("yaml", false, "只输出 capabilities: 段（可直接存成 capabilities 文件）")
	var headers headerList
	fs.Var(&headers, "header", "反射请求附带的 metadata（k=v，可重复）")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var di *descriptorIndex
	switch {
	case *target != "" && *file != "":
		fmt.Fprintln(os.Stderr, "spec: --target 与 --file 只能给一个（反射与描述符集是同一份事实源的两种来源）")
		return 2
	case *target != "":
		idx, err := specFromReflection(*target, *tlsOn, *caFile, headers, *out)
		if err != nil {
			fmt.Fprintln(os.Stderr, "spec: "+err.Error())
			return 2
		}
		di = idx
	case *file != "":
		idx, err := loadDescriptorSet(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "spec: "+err.Error())
			return 2
		}
		di = idx
	default:
		fmt.Fprintln(os.Stderr, "spec: 需要 --target <host:port>（服务反射）或 --file <descriptorset.pb>")
		return 2
	}

	decl, err := buildDeclaration(di)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spec: "+err.Error())
		return 2
	}
	for _, sk := range decl.Skipped {
		fmt.Fprintf(os.Stderr, "spec: 跳过 %s（%s）\n", sk.Method, sk.Reason)
	}

	if *asYAML {
		s := renderCapabilitiesYAML(decl)
		fmt.Print(s)
		fmt.Fprintf(os.Stderr, "把上面这段存成文件（建议 %s），实例里写 capabilities_file: <该文件>，\n"+
			"并在实例的 config 里加上 spec: %q、spec_sha256: %q。\n",
			strings.TrimSuffix(*out, filepath.Ext(*out))+".capabilities.yaml", decl.SpecFile, decl.SpecSHA256)
		return 0
	}
	buf, merr := json.MarshalIndent(decl, "", "  ")
	if merr != nil {
		fmt.Fprintln(os.Stderr, "spec: "+merr.Error())
		return 1
	}
	fmt.Println(string(buf))
	return 0
}

// specFromReflection 连上去、抓全描述符、规范化落盘，再返回索引。
func specFromReflection(target string, useTLS bool, caFile string, headers headerList, out string) (*descriptorIndex, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	creds, err := reflectionCreds(useTLS, caFile)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, "连不上 "+target+": "+err.Error())
	}
	defer conn.Close()

	if len(headers) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(headers.pairs()...))
	}
	rc, err := dialReflection(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	fdps, err := collect(rc)
	if err != nil {
		return nil, err
	}
	raw, files, err := canonicalSet(fdps)
	if err != nil {
		return nil, err
	}
	idx, err := indexFromSetBytes(raw)
	if err != nil {
		return nil, err
	}
	_ = files

	path := strings.TrimSpace(out)
	if path == "" {
		base := strings.NewReplacer(":", "_", "/", "_").Replace(target)
		path = base + ".descriptorset.pb"
	}
	abs, aerr := filepath.Abs(path)
	if aerr != nil {
		return nil, types.E(types.ErrBadArgument, "输出路径无法解析: "+aerr.Error())
	}
	if werr := os.WriteFile(abs, raw, 0o644); werr != nil {
		return nil, types.E(types.ErrBadArgument, "写描述符集失败: "+werr.Error())
	}
	idx.File = abs
	return idx, nil
}

func reflectionCreds(useTLS bool, caFile string) (credentials.TransportCredentials, error) {
	if !useTLS {
		return insecure.NewCredentials(), nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "ca-file 读不到: "+err.Error())
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, types.E(types.ErrBadArgument, "ca-file 里没有可用的 PEM 证书: "+caFile)
		}
		cfg.RootCAs = pool
	}
	return credentials.NewTLS(cfg), nil
}

// renderCapabilitiesYAML 只输出 `capabilities:` 段（与 http 插件的 --yaml 同形）。
//
// 手写而不是走 yaml 库：这一段的形状是固定的（能力名 → input/output/write），
// 参数顺序可控，输出的字节稳定——贴进 config 不会有惊喜。JSON 的 input 直接以内联
// JSON 写 value 也是合法 YAML（YAML 是 JSON 的超集）。
func renderCapabilitiesYAML(d declaration) string {
	names := make([]string, 0, len(d.Capabilities))
	for n := range d.Capabilities {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("capabilities:\n")
	for _, n := range names {
		c := d.Capabilities[n]
		in, _ := json.Marshal(c.Input)
		out, _ := json.Marshal(c.Output)
		fmt.Fprintf(&b, "  %s:\n    input: %s\n    output: %s\n    write: %t\n", n, in, out, c.Write)
	}
	return b.String()
}

// headerList 是 `--header k=v` 的收集器。
type headerList []string

func (h *headerList) String() string { return strings.Join(*h, ",") }
func (h *headerList) Set(v string) error {
	if !strings.Contains(v, "=") {
		return fmt.Errorf("--header 需要 k=v 形态：%s", v)
	}
	*h = append(*h, v)
	return nil
}

func (h headerList) pairs() []string {
	out := make([]string, 0, len(h))
	for _, kv := range h {
		k, v, _ := strings.Cut(kv, "=")
		out = append(out, k, v)
	}
	return out
}
