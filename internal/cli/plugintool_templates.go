package cli

import (
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlMarshal 序列化 pluginYAML（缩进 2，与 yaml.v3 默认一致）。
func yamlMarshal(p pluginYAML) ([]byte, error) {
	return yaml.Marshal(p)
}

// 骨架生成采用**占位符替换**而不是 fmt.Sprintf：生成的 Go 代码里本身含有
// `%v`/`%q` 之类的动词，用格式化字符串会一路 `%%` 转义，改一行就要数一遍。
const (
	phKind    = "{KIND}"
	phDriver  = "{DRIVER}"
	phSDKV    = "{SDKV}"
	phCaps    = "{CAPS}"
	phSchemas = "{SCHEMAS}"
	phOutputs = "{OUTPUTS}"
	phWrites  = "{WRITES}"
	phBounds  = "{BOUNDS}"
	phInvoke  = "{INVOKE}"
)

// goModTemplate 生成骨架 go.mod（module + require loom-sdk + replace 占位）。
//
// module 路径是占位（`example.com/...`）：作者发布自己的插件时改成自己的仓库路径。
// SDK 已经是可 `go get` 的 module（ADR-056，tag `sdk/vX.Y.Z`），但骨架默认仍写
// `v0.0.0` + 注释掉的 `replace` —— 因为 `plugin init` 在离线/仓库内也要能 build，
// 不能默认依赖去 proxy 拉一个刚打的 tag；要直接依赖已发布版本时把 require 改成
// `github.com/waylondev/loom/sdk v0.3.0` 并删掉 replace。
func goModTemplate(kind, driver string) string {
	return strings.NewReplacer(phKind, kind, phDriver, driver, phSDKV, sdkVersionConst(),
		"{GOVER}", goDirectiveVersion()).Replace(`module example.com/loom-plugin-{KIND}-{DRIVER}

go {GOVER}

require github.com/waylondev/loom/sdk v0.0.0

// SDK 的协议版本在 manifest 的 sdk_version 字段（{SDKV}）里声明；go.mod 的版本号
// 只是占位。两种接法二选一：
//   1) 依赖已发布的 SDK：把上面 require 改成 github.com/waylondev/loom/sdk v0.3.0
//   2) 指向本机 SDK 目录（在 loom 仓库内开发可省略，go.work 会自动解析）：
// replace github.com/waylondev/loom/sdk => /path/to/loom/sdk
`)
}

// goDirectiveVersion 返回宿主自身运行的 Go 版本（"1.26.11" 形式，去掉 go 前缀）。
//
// 不写死版本号：写死的 go 指令会随工具链升级变成"过期声明"，而高于本机版本时
// 还会触发 GOTOOLCHAIN 下载（离线环境直接 `go test` 失败）。写宿主自己的版本，
// 生成的骨架就一定能在作者这台机器上编译。
func goDirectiveVersion() string {
	return strings.TrimPrefix(runtime.Version(), "go")
}

// manifestStructSrc 是 manifest 类型定义（validate 输出与 main_test 共用）。
const manifestStructSrc = `// manifest 与宿主 internal/registry.Manifest 的 json 标签一致（04 §3）。
//
// 这些字段不是"文档"，是**机制**：写了才生效。write_capabilities 决定审计分类
// （ADR-043），boundaries 决定哪个人参必须落在 instance root 内（ADR-043/045），
// output_schemas 决定运行期对账拿什么比（ADR-044），config_schemas 决定命令树生成
// 什么 flag（ADR-041/043/045）。漏写不会报错，只会让对应机制静默失效。
type manifest struct {
	Kind          string                     ` + "`json:\"kind\"`" + `
	Driver        string                     ` + "`json:\"driver\"`" + `
	Version       string                     ` + "`json:\"version\"`" + `
	SDKVersion    string                     ` + "`json:\"sdk_version\"`" + `
	Capabilities  []string                   ` + "`json:\"capabilities\"`" + `
	ConfigSchemas map[string]json.RawMessage ` + "`json:\"config_schemas,omitempty\"`" + `
	OutputSchemas map[string]json.RawMessage ` + "`json:\"output_schemas,omitempty\"`" + `
	// ADR-043：哪些能力走写路径（审计分类，不是授权——能不能写由目标系统决定）。
	WriteCapabilities []string ` + "`json:\"write_capabilities,omitempty\"`" + `
	// ADR-043/045：声明式边界。宿主只做机制（root 归一化 + 越界判定），
	// param 是入参名，source 目前只支持 "root"（取 instance 的 root）。
	Boundaries []manifestBound ` + "`json:\"boundaries,omitempty\"`" + `
}

// manifestBound 是一条声明式边界（ADR-043）。
type manifestBound struct {
	Capability string ` + "`json:\"capability,omitempty\"`" + `
	Param      string ` + "`json:\"param\"`" + `
	Source     string ` + "`json:\"source\"`" + `
}

// buildManifest 是 manifest 的**单一事实源**：validate 输出它，main_test.go 也读它
// ——用同一份声明去断言 Invoke 的真实返回（插件侧 golden 对账，docs/10 §3.3）。
func buildManifest() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
{CAPS}
		},
		ConfigSchemas: map[string]json.RawMessage{
{SCHEMAS}
		},
		OutputSchemas: map[string]json.RawMessage{
{OUTPUTS}
		},
		WriteCapabilities: []string{
{WRITES}
		},
		Boundaries: []manifestBound{
{BOUNDS}
		},
	}
}
`

// implSrc 是连接层与 Handler 的固定部分（不含 Invoke 的分派体）。
const implSrc = `// impl 是该 kind 的实现（通配实例 "*"：单进程服务任意多实例，ADR-012）。
type impl struct {
	mu   sync.Mutex
	conn map[string]bool // instanceID -> 已连接
}

func newImpl() *impl { return &impl{conn: map[string]bool{}} }

// Connect 建立 per-instance 连接（mock：仅记录；真实插件在此用 cfg.DSN/Params 建连，
// 且必须 fail-closed：取不到凭据就报错，不静默降级到空值/明文，I8）。
//
// 注意：不是所有 kind 都有 DSN——MQ 可能是 endpoint，对象存储可能是 bucket。骨架只要
// 求"连接所需的东西至少给了一样"，具体哪样由你的 kind 决定。
// 另：instance 的 root 是**宿主的**声明式边界，不进 ConnConfig（插件看不到、也不需要）,
// 路径越界由宿主在调用前判定。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	if cfg.DSN == "" && len(cfg.Params) == 0 {
		return types.E(types.ErrBadArgument, "dsn 或 params 至少提供一个")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.conn[instanceID] = true
	return nil
}

func (i *impl) connected(instanceID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.conn[instanceID]
}

// Close 释放连接（宿主每次请求结束都会调用；不要在这里做业务语义）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.conn, instanceID)
	return nil
}

// Invoke 是唯一的 Handler 入口（ADR-041：能力名 + params，不按 kind 分支）。
//
// 约定：params 是**宿主原样搬运**的入参（array/object/enum 已在宿主侧还原成结构值）；
// 这里只做"能力名 → 目标系统调用"的翻译与结果映射，错误用 types.E 带类别码原样返回，
// 文本不改写（I4）。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if !i.connected(instanceID) {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	switch capability {
{INVOKE}
	}
	return nil, types.E(types.ErrServiceNotAvailable, "capability not implemented: "+capability)
}
`

// mainGoTemplate 生成骨架 main.go（mock 后端；作者替换为真实驱动）。
func mainGoTemplate(kind, driver string) string {
	src := `// Command loom-plugin-{KIND}-{DRIVER} 是 {KIND} 类插件骨架（loom plugin init 生成）。
//
// 当前为 mock 后端（内存），用于打通 init → build → install → schema → 调用 → 对账
// 整条链路；把 impl 里的 mock 逻辑换成真实驱动（官方/事实标准客户端，04 §10），
// 并在 Connect 里用 cfg.DSN / cfg.Params 建立连接。
//
// 声明面是这个插件的一半：buildManifest 里的 config_schemas / output_schemas /
// write_capabilities / boundaries 决定宿主生成什么命令、套哪些边界、记哪类审计、
// 拿什么对账。改实现时**同一次提交里**改声明。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = {KINDQ}
	driver     = {DRIVERQ}
	version    = "0.1.0"
	sdkVersion = {SDKVQ}
)

` + manifestStructSrc + `
` + implSrc + `
func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, _ := json.Marshal(buildManifest())
		fmt.Println(string(b))
		return
	}
	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{"*": newImpl()})
}
`
	return strings.NewReplacer(
		phKind, kind,
		phDriver, driver,
		"{KINDQ}", strconv.Quote(kind),
		"{DRIVERQ}", strconv.Quote(driver),
		"{SDKVQ}", strconv.Quote(sdkVersionConst()),
		phSchemas, schemaLines(kind),
		phOutputs, outputLines(kind),
		phWrites, writeLines(kind),
		phBounds, boundLines(kind),
		phInvoke, invokeCases(kind),
		phCaps, capLines(defaultCaps(kind)),
	).Replace(src)
}

// decl 是「能力名 + JSON 文本」的一条声明（用于 config/output schema 行）。
type decl struct{ name, json string }

// emitDecls 把声明渲染成 map 字面量里的行（三 tab 缩进 + trailing comma）。
func emitDecls(list []decl) string {
	var b strings.Builder
	for _, d := range list {
		b.WriteString("\t\t\t" + strconv.Quote(d.name) + ": json.RawMessage(`" + d.json + "`),\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// emitStrings 把字符串列表渲染成 slice 字面量里的行。
func emitStrings(list []string) string {
	var b strings.Builder
	for _, s := range list {
		b.WriteString("\t\t\t" + strconv.Quote(s) + ",\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func capLines(caps []string) string { return emitStrings(caps) }

func schemaLines(kind string) string { return emitDecls(configSchemas(kind)) }

func outputLines(kind string) string { return emitDecls(outputSchemas(kind)) }

func writeLines(kind string) string { return emitStrings(writeCapabilities(kind)) }

// boundLines 渲染 boundaries 字面量行（ADR-043/045：file 类默认 4 条，逐能力声明）。
func boundLines(kind string) string {
	var b strings.Builder
	for _, bound := range boundaryDecls(kind) {
		b.WriteString("\t\t\t{Capability: " + strconv.Quote(bound[0]) +
			", Param: " + strconv.Quote(bound[1]) + ", Source: \"root\"},\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// configSchemas 是骨架的入参声明（示范 array / object / enum / default，ADR-043/045）。
//
// 刻意写得比"最小可用"多一点：作者照抄的形状就是团队以后维护的形状——骨架给的
// 是最小**契约正确**的样例，不是最小能跑的样例。
func configSchemas(kind string) []decl {
	switch kind {
	case "db":
		return []decl{
			{"db.query", `{"type":"object","required":["sql"],"properties":{"sql":{"type":"string","description":"SQL 语句，原样交给驱动（宿主不切分、不改写）"},"args":{"type":"array","items":{"type":"string"},"description":"绑定参数，按驱动占位符语义原样下传"},"format":{"type":"string","enum":["table","json"],"default":"json","description":"结果呈现偏好；宿主不解析，仅下传"}}}`},
			{"db.schema", `{"type":"object","properties":{"table":{"type":"string","description":"只看单表；空 = 全部"}}}`},
			{"db.write", `{"type":"object","required":["sql"],"properties":{"sql":{"type":"string","description":"写语句"},"if_exists":{"type":"string","enum":["fail","replace","ignore"],"default":"fail","description":"对象已存在时的行为（DDL 场景）"}}}`},
		}
	case "mq":
		return []decl{
			{"mq.consume", `{"type":"object","required":["topic"],"properties":{"topic":{"type":"string"},"max_messages":{"type":"integer","default":100,"description":"单次最多取多少条"},"ack_mode":{"type":"string","enum":["auto","manual"],"default":"auto","description":"确认语义"}}}`},
			{"mq.publish", `{"type":"object","required":["topic"],"properties":{"topic":{"type":"string"},"payload":{"type":"object","description":"消息体（任意 JSON）"},"headers":{"type":"object","description":"消息头（任意 JSON）"}}}`},
		}
	case "file":
		return []decl{
			{"file.list", `{"type":"object","properties":{"path":{"type":"string","description":"root 内目录路径；空 = root 本身"}}}`},
			{"file.open", `{"type":"object","required":["path"],"properties":{"path":{"type":"string","description":"root 内文件路径"},"offset":{"type":"integer","default":0,"description":"起始字节偏移；大文件靠 offset 翻页"},"max_bytes":{"type":"integer","default":1048576,"description":"单次最多读多少字节"}}}`},
			{"file.write", `{"type":"object","required":["path","data"],"properties":{"path":{"type":"string","description":"root 内文件路径"},"data":{"type":"string","description":"写入内容（宿主不加编码，插件按自己的协议处理）"}}}`},
			{"file.delete", `{"type":"object","required":["path"],"properties":{"path":{"type":"string","description":"root 内文件路径"}}}`},
		}
	}
	// 自定义 kind（ADR-043「一切皆插件」）：给一条自洽的示例能力，示范数组与对象入参。
	c := kind + "." + kind
	return []decl{
		{c, `{"type":"object","properties":{"target":{"type":"string","description":"示例入参，按真实语义收紧"},"tags":{"type":"array","items":{"type":"string"},"description":"示例数组入参（一一对应真实参数）"},"meta":{"type":"object","description":"示例对象入参"}}}`},
	}
}

// outputSchemas 是骨架的出参声明（ADR-041：插件自述；ADR-044：宿主拿它做运行期对账）。
//
// 必须与 Invoke 的真实返回同形——main_test.go 会断言这一点（插件侧 golden 对账）。
func outputSchemas(kind string) []decl {
	switch kind {
	case "db":
		return []decl{
			{"db.query", `{"type":"object","required":["columns","rows","row_count"],"properties":{"columns":{"type":"array","items":{"type":"string"}},"rows":{"type":"array"},"row_count":{"type":"integer"}}}`},
			{"db.schema", `{"type":"object","required":["tables"],"properties":{"tables":{"type":"array"}}}`},
			{"db.write", `{"type":"object","required":["affected"],"properties":{"affected":{"type":"integer"}}}`},
		}
	case "mq":
		return []decl{
			{"mq.consume", `{"type":"object","required":["messages","next_offset"],"properties":{"messages":{"type":"array"},"next_offset":{"type":"integer","description":"续读游标；-1 表示没有更多"}}}`},
			{"mq.publish", `{"type":"object","properties":{},"additionalProperties":false}`},
		}
	case "file":
		return []decl{
			{"file.list", `{"type":"object","required":["entries"],"properties":{"entries":{"type":"array"}}}`},
			{"file.open", `{"type":"object","required":["offset","data","trunc"],"properties":{"offset":{"type":"integer"},"data":{"type":"string","description":"该块内容（插件决定编码，base64 请在 description 里写明）"},"trunc":{"type":"boolean","description":"是否被 max_bytes 截断"}}}`},
			{"file.write", `{"type":"object","required":["affected"],"properties":{"affected":{"type":"integer","description":"写入字节数"}}}`},
			{"file.delete", `{"type":"object","required":["deleted"],"properties":{"deleted":{"type":"boolean"}}}`},
		}
	}
	c := kind + "." + kind
	return []decl{
		{c, `{"type":"object","required":["capability"],"properties":{"capability":{"type":"string"},"target":{"type":"string"},"tags":{"type":"array"},"meta":{"type":"object"}}}`},
	}
}

// writeCapabilities 是写路径声明（ADR-043：审计分类，不是授权）。
func writeCapabilities(kind string) []string {
	switch kind {
	case "db":
		return []string{"db.write"}
	case "mq":
		return []string{"mq.publish"}
	case "file":
		return []string{"file.write", "file.delete"}
	}
	return nil // 自定义 kind 的示例能力是只读的；有写能力时在这里加
}

// boundaryDecls 是声明式边界（ADR-043/045）：{capability, param}，source 恒 root。
//
// file 类必须声明，否则 pathroot 边界在校验前就被跳到插件里了——宿主不猜哪个人参
// 是路径。自定义 kind 若也有路径语义，同样在这里加一行。
func boundaryDecls(kind string) [][2]string {
	if kind != "file" {
		return nil
	}
	return [][2]string{
		{"file.list", "path"},
		{"file.open", "path"},
		{"file.write", "path"},
		{"file.delete", "path"},
	}
}

// invokeCases 生成 switch capability 的分派体（mock 实现，结构与真实驱动一致：
// 翻译参数 → 调驱动 → 映射结果）。
func invokeCases(kind string) string {
	switch kind {
	case "db":
		return strings.Join([]string{
			`	case "db.query":`,
			`		// 真实实现：db.QueryContext(ctx, params["sql"], params["args"]...) 后逐行扫描。`,
			`		return map[string]any{"columns": []string{"x"}, "rows": [][]any{{1}}, "row_count": 1}, nil`,
			`	case "db.schema":`,
			`		// 真实实现：从驱动的 catalog/元数据接口读表结构。`,
			`		return map[string]any{"tables": []any{}}, nil`,
			`	case "db.write":`,
			`		// 真实实现：db.ExecContext；affected 用驱动给出的真实计数（多语句自己累加）。`,
			`		return map[string]any{"affected": 0}, nil`,
		}, "\n")
	case "mq":
		return strings.Join([]string{
			`	case "mq.consume":`,
			`		// 真实实现：按 max_messages 拉一批，返回 next_offset 游标（ADR-009：一次调用终结）。`,
			`		return map[string]any{"messages": []any{}, "next_offset": -1}, nil`,
			`	case "mq.publish":`,
			`		// 真实实现：把 payload/headers 序列化后发往 topic；错误原样带类别码上抛。`,
			`		return map[string]any{}, nil`,
		}, "\n")
	case "file":
		return strings.Join([]string{
			`	case "file.list":`,
			`		// params["path"] 已被宿主按 boundaries 归一化到 instance root 内。`,
			`		return map[string]any{"entries": []any{}}, nil`,
			`	case "file.open":`,
			`		// 真实实现：seek 到 params["offset"]，最多读 params["max_bytes"] 字节。`,
			`		return map[string]any{"offset": 0, "data": "", "trunc": false}, nil`,
			`	case "file.write":`,
			`		return map[string]any{"affected": 0}, nil`,
			`	case "file.delete":`,
			`		return map[string]any{"deleted": true}, nil`,
		}, "\n")
	}
	c := kind + "." + kind
	return strings.Join([]string{
		`	case ` + strconv.Quote(c) + `:`,
		`		// 自定义 kind：所有能力都从这里分发。参数已是结构值（array/object 由宿主还原）。`,
		`		return map[string]any{"capability": capability, "target": params["target"], "tags": params["tags"], "meta": params["meta"]}, nil`,
	}, "\n")
}

// mainTestTemplate 生成骨架 main_test.go：用 sdk/testing 的 mock host 跑单测，
// 让插件**无需真实 loom 宿主**即可验证调用链路（M4 验收点）。
//
// 第二个测试是**插件侧 golden 对账**（docs/10 §3.3）：遍历 buildManifest 的全部能力，
// 断言真实返回的键集与 output_schemas 一致。宿主运行期也做同一比对（ADR-044），
// 这里让漂移在 `go test` 阶段就红，而不是等 agent 在 warnings 里发现。
func mainTestTemplate(kind, driver string) string {
	src := `package main

import (
	"context"
	"encoding/json"
	"testing"

	loomtest "github.com/waylondev/loom/sdk/testing"
	"github.com/waylondev/loom/sdk/types"
)

// TestHostInvoke 用 sdk/testing 的 mock host 走宿主视角的调用序列：
// 挂载实现 → Connect → 逐能力 Invoke → Close。无需启动真实 loom。
func TestHostInvoke(t *testing.T) {
	h := loomtest.New(map[string]any{"*": newImpl()})
	ctx := context.Background()

	if !h.HasHandler() {
		t.Fatal("expected handler mounted")
	}
	if err := h.Connect(ctx, "demo", types.ConnConfig{DSN: "mock://local"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	for _, cap := range buildManifest().Capabilities {
		if _, err := h.Invoke(ctx, "demo", cap, map[string]any{}); err != nil {
			t.Fatalf("%s: %v", cap, err)
		}
	}
	if err := h.Close(ctx, "demo"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestOutputSchemasMatchInvoke 是插件侧 golden 对账（ADR-044 的提交前版本）：
// 每个声明了 output_schemas 的能力，真实返回的键必须全部被声明、required 键必须齐全。
// 失败说明"声明与实现是两份事实"，改哪个都行——但不能不一致。
func TestOutputSchemasMatchInvoke(t *testing.T) {
	m := buildManifest()
	h := loomtest.New(map[string]any{"*": newImpl()})
	ctx := context.Background()
	if err := h.Connect(ctx, "demo", types.ConnConfig{DSN: "mock://local"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer h.Close(ctx, "demo")

	for _, cap := range m.Capabilities {
		raw, declared := m.OutputSchemas[cap]
		if !declared {
			t.Fatalf("%s: 未声明 output_schemas（ADR-041 要求自述出参）", cap)
		}
		var sch struct {
			Required   []string       ` + "`json:\"required\"`" + `
			Properties map[string]any ` + "`json:\"properties\"`" + `
		}
		if err := json.Unmarshal(raw, &sch); err != nil {
			t.Fatalf("%s: output_schemas 不是合法 JSON: %v", cap, err)
		}

		out, err := h.Invoke(ctx, "demo", cap, map[string]any{})
		if err != nil {
			t.Fatalf("%s: %v", cap, err)
		}
		result, ok := out.(map[string]any)
		if !ok {
			t.Fatalf("%s: result 不是 JSON 对象（%T）", cap, out)
		}
		for _, k := range sch.Required {
			if _, has := result[k]; !has {
				t.Errorf("%s: result 缺少 required 键 %q", cap, k)
			}
		}
		if len(sch.Properties) == 0 {
			continue // 声明未描述形状（如空对象出参）：不虚构约束
		}
		for k := range result {
			if _, has := sch.Properties[k]; !has {
				t.Errorf("%s: result 出现未声明键 %q（改实现或改声明，但别让两者不一致）", cap, k)
			}
		}
	}
}
`
	return strings.NewReplacer(phKind, kind, phDriver, driver).Replace(src)
}

// pluginExampleYAML 生成 plugin.example.yaml：展示完整声明面的写法（供作者参考；
// 不影响 build/install——真正的 manifest 由插件二进制的 validate 子命令输出）。
func pluginExampleYAML(kind, driver string) string {
	var caps strings.Builder
	for _, c := range defaultCaps(kind) {
		caps.WriteString("  - " + c + "\n")
	}
	src := `# 完整声明面示例（04 §3 / ADR-043/044/045/046）。init 生成的 plugin.yaml 只是
# 索引；真正的 manifest 由插件的 ` + "`validate`" + ` 子命令输出（见 main.go 的 buildManifest）。
apiVersion: loom/v1
kind: {KIND}
driver: {DRIVER}
binary: loom-plugin-{KIND}-{DRIVER}
version: 0.1.0
sdkVersion: {SDKV}
description: TODO: 描述这个插件做什么
capabilities:
{CAPS}
# —— 以下声明写在 buildManifest 里（validate 输出），写了机制才生效：
#
# write_capabilities: [db.write]        # 写审计分类（ADR-043，不是授权）
#
# boundaries:                            # 声明式边界（ADR-043/045）
#   - capability: file.open
#     param: path
#     source: root                       # 目前只支持 root（取 instance 的 root）
#   - capability: file.write
#     param: path
#     source: root
#
# 入参元数据（ADR-045，写在 config_schemas 的 properties 里）：
#   enum:    ["a","b"]                   # 宿主做成员判断，违规 BAD_ARGUMENT
#   default: "a"                         # 只进 help 文本，宿主**不注入**
#   array:   {"type":"array","items":{"type":"string"}}   # 一等入参
#   object:  {"type":"object"}                             # 一等入参
#
# output_schemas（ADR-041/044）：声明与 Invoke 真实返回必须同形；宿主每次成功调用都
# 会拿它做运行期对账，不一致进信封 warnings。main_test.go 里有插件侧 golden 断言。
`
	return strings.NewReplacer(
		phKind, kind,
		phDriver, driver,
		phSDKV, sdkVersionConst(),
		"{CAPS}", strings.TrimRight(caps.String(), "\n"),
	).Replace(src)
}
