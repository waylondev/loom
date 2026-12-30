// 插件入口：manifest 自述（validate 子命令）+ go-plugin 服务端（ADR-041/047）。
//
// 声明面是**唯一事实源**：宿主用它的 capabilities 生成命令树、用 config_schemas
// 生成 flag、用 output_schemas 做运行期对账（ADR-044）。改实现必须同步改这里，
// 否则插件自己 main_test.go 的 TestOutputSchemasMatchInvoke 先红。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

// buildManifest 是 manifest 的唯一构造点（validate 与单测都读它，ADR-047）。
func buildManifest() manifest {
	return manifest{
		Kind:         kind,
		Driver:       driver,
		Version:      version,
		SDKVersion:   sdkVersion,
		Capabilities: []string{"http.get", "http.send", "http.auth"},
		ConfigSchemas: map[string]json.RawMessage{
			"http.get": json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "相对 base_url 的路径（以 / 开头，不能含 scheme）；可带 ?k=v 查询串，会解析进 query 而不是编码进路径"},
    "query": {"type": "object", "description": "查询参数（JSON 对象；值为字符串/数字/布尔或它们的数组）"},
    "headers": {"type": "object", "description": "附加请求头（JSON 对象）"},
    "max_bytes": {"type": "integer", "default": 1048576, "description": "响应体读取上限（字节）；超出时 truncated=true 并给 warnings，0 表示不截断（下载资产/校验摘要时用）"},
    "dry_run": {"type": "boolean", "description": "只计算请求并回显（method/url/头名/body 字节数），不发网络"}
  },
  "required": ["path"],
  "additionalProperties": false
}`),
			"http.send": json.RawMessage(`{
  "type": "object",
  "properties": {
    "method": {"type": "string", "description": "任意 HTTP 方法（大小写不敏感）；不是白名单，只做 token 格式校验"},
    "path": {"type": "string", "description": "相对 base_url 的路径（以 / 开头，不能含 scheme）；可带 ?k=v 查询串，会解析进 query 而不是编码进路径"},
    "query": {"type": "object", "description": "查询参数（JSON 对象；值为字符串/数字/布尔或它们的数组）"},
    "headers": {"type": "object", "description": "附加请求头（JSON 对象）"},
    "body": {"type": "string", "description": "请求体原文（不重新编码；JSON 请自带引号与转义）。与 form/multipart 互斥"},
    "form": {"type": "object", "description": "application/x-www-form-urlencoded 表单（JSON 对象；值可为标量或标量数组）。与 body/multipart 互斥"},
    "multipart": {"type": "object", "description": "multipart/form-data：键是字段名，值是标量（文本段）或 {file: \"<本地路径>\"}（文件段，可带 filename / content_type）。与 body/form 互斥；整体上限 64 MiB"},
    "content_type": {"type": "string", "description": "请求 Content-Type；缺省且有 body 时按 application/json。form/multipart 自带 Content-Type，不接受此参数"},
    "max_bytes": {"type": "integer", "default": 1048576, "description": "响应体读取上限（字节）；超出时 truncated=true 并给 warnings，0 表示不截断（下载资产/校验摘要时用）"},
    "dry_run": {"type": "boolean", "description": "只计算请求并回显（method/url/头名/body 字节数），不发网络"}
  },
  "required": ["method", "path"],
  "additionalProperties": false
}`),
			// auth 是**本地凭据动作**（ADR-143）：两段式授权码的 start/finish/status。
			// 它不发业务请求，所以出参不复用 httpOutputSchema（那个形状讲的是"对端回了什么"）。
			"http.auth": json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["start", "finish", "status", "logout"], "description": "start | finish | status | logout（回显本次动作）"},
    "code": {"type": "string", "description": "finish 时粘贴授权码（异地浏览器用）；给了就不再等本机回调"}
  },
  "required": ["action"],
  "additionalProperties": false
}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"http.get":  httpOutputSchema,
			"http.send": httpOutputSchema,
			"http.auth": authOutputSchema,
		},
		// 写审计分类（ADR-043）：GET 与 send 拆开，方法语义在**声明面**上分好，
		// 而不是让宿主去 if method == "POST"。
		WriteCapabilities: []string{"http.send"},
	}
}

// authOutputSchema 是 `http.auth` 的出参形状：三个动作各给一段，**都不回显令牌**。
//
// 为什么不复用 httpOutputSchema：那个形状描述的是"对端返回了什么"（status/headers/body），
// 而授权码动作的产出是"本机凭据状态 + 下一步该干什么"。硬套会让 agent 以为 body 里是令牌。
var authOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["start", "finish", "status", "logout"], "description": "start | finish | status | logout"},
    "authorize_url": {"type": "string", "description": "start：可直接在浏览器打开的授权 URL（只含 state/challenge，不含凭据）"},
    "redirect_uri": {"type": "string", "description": "start/finish：本机回调地址（http://127.0.0.1:<redirect_port>/callback）"},
    "pending_file": {"type": "string", "description": "start：state 与 PKCE verifier 的落盘位置（0600，finish 后删除）"},
    "expires_at": {"type": "string", "description": "start：授权请求的截止时间；finish：令牌到期时间（RFC3339，空表示对端没给 expires_in）"},
    "next": {"type": "string", "description": "start：给 agent 的下一步动作（照做即可，不需要猜）"},
    "token_file": {"type": "string", "description": "finish/status：令牌所在文件（0600，绝对路径）"},
    "scope": {"type": "string", "description": "finish/status：令牌实际获得的 scope"},
    "token_type": {"type": "string", "description": "finish：对端返回的 token_type"},
    "has_refresh": {"type": "boolean", "description": "finish/status：是否带回 refresh_token（loom 不自动续，仅如实报告）"},
    "note": {"type": "string", "description": "finish：关于后续调用与过期语义的一句话"},
    "present": {"type": "boolean", "description": "status：token_file 里是否有可用令牌"},
    "expired": {"type": "boolean", "description": "status：令牌是否已过期（留 30s 余量）"},
    "reason": {"type": "string", "description": "status：没有令牌的原因（只说原因，不回显令牌）"},
    "pending": {"type": "boolean", "description": "status：是否有一个未完成的授权请求"},
    "pending_expires_at": {"type": "string", "description": "status：未完成授权的截止时间"},
    "removed": {"type": "array", "description": "logout：真的被删掉的文件（不存在的不列）", "items": {"type": "string"}}
  },
  "required": ["action"]
}`)

// httpOutputSchema 是两个能力共用的出参形状。
//
// 为什么统一成一层：agent 只认一次结构就够（10 §3.2 的"8 种形状"问题的止损点）。
// status 是数据（4xx/5xx 不转错误）；body 是**原文透传**——插件不解析、不重排、不另给结构化副本
// （ADR-088：JSON 响应不再重复输出一份解析结果）。
var httpOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "status": {"type": "integer", "description": "HTTP 状态码；3xx/4xx/5xx 照实返回，不转成 error"},
    "headers": {"type": "object", "description": "响应头（键小写，多值以 \", \" 连接）", "additionalProperties": {"type": "string"}},
    "body": {"type": "string", "description": "响应体原文：encoding=utf8 时为原样文本（JSON/XML/HTML 都不改写），base64 时为原文字节的 base64"},
    "encoding": {"type": "string", "description": "utf8 | base64"},
    "size": {"type": "integer", "description": "返回的字节数（截断后）"},
    "truncated": {"type": "boolean", "description": "是否因 max_bytes 截断（为 true 时信封 warnings 必有一条说明）"},
    "bytes_total": {"type": "integer", "description": "整份响应的字节数；-1 表示对端未给长度（chunked）"},
    "set_cookie": {"type": "array", "description": "响应的 Set-Cookie 原值数组（headers 里的同名项按 RFC 7230 用逗号合并，Set-Cookie 不可合并，做 cookie 串联看这里）", "items": {"type": "string"}},
    "request": {"type": "object", "description": "实际发出的请求（凭据已脱敏）",
      "properties": {"method": {"type": "string"}, "url": {"type": "string"}},
      "required": ["method", "url"]},
    "dry_run": {"type": "boolean", "description": "--dry-run 时为 true：这次没有发网络，下面给的是「将要发出的请求」"},
    "sent": {"type": "boolean", "description": "是否真的发出去了；--dry-run 时为 false"},
    "body_bytes": {"type": "integer", "description": "--dry-run 时：将要发送的请求体的字节数"},
    "max_bytes": {"type": "integer", "description": "--dry-run 时：本次生效的响应读取上限"},
    "content_type": {"type": "string", "description": "--dry-run 时：将要发送的 Content-Type（没设则缺省）"},
    "body_kind": {"type": "string", "description": "--dry-run 时：请求体形状 text | form | multipart（无请求体则省略）"},
    "note": {"type": "string", "description": "--dry-run 时：一句话说明这次只算请求、不发网络"},
    "credentials_skipped": {"type": "array", "description": "--dry-run 时：为不发网络而**没做**的凭据前置往返（oauth2 令牌 / Jenkins crumb）；空则省略", "items": {"type": "string"}}
  },
  "required": ["request"],
  "description": "两种态共用一个形状：响应态给 status/headers/body/encoding/size/truncated/bytes_total（这些键在响应态**一定**存在），--dry-run 态只给 request 与 dry_run/sent/body_bytes 等预演字段。为什么 required 只钉 request：JSON Schema 的 required 无法表达「必给其中之一」，把响应态独有的键也钉成 required 会让每次 --dry-run 都报「缺键」；形状与语义靠 properties 的 description 说清（ADR-135）"
}`)

func main() {
	// spec 子命令（ADR-125）：把一份 OpenAPI/Swagger 文档投影成**能力声明**。
	// 它只输出数据（JSON 或 YAML 片段），不落盘、不改 config、不需要实例已存在——
	// 生成的声明由用户（或脚本）贴进 config.yaml / capabilities_file。
	// 为什么在这里而不是宿主里：解析 spec 需要知道 OpenAPI 是什么，那是插件的职责
	// （§3：宿主永不允许认识具体协议）。
	if len(os.Args) > 1 && os.Args[1] == "spec" {
		os.Exit(runSpec(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, _ := json.Marshal(buildManifest())
		fmt.Println(string(b))
		return
	}

	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: types.SDKVersion,
	}, map[string]any{
		// 通配挂载：HTTP 无连接状态，任何 instance 名都应由同一实现按自己的配置服务。
		"*": &impl{insts: map[string]*instance{}},
	})
}

// runSpec 实现 `spec` 子命令。
//
//	loom-plugin-http-raw spec --file openapi.yaml          # JSON（机器读全量声明）
//	loom-plugin-http-raw spec --file openapi.yaml --yaml   # 只输出 capabilities:（存成 capabilities 文件）
//
// 退出码：0 成功；2 参数/解析错误（与宿主 BAD_ARGUMENT 对齐，脚本可分支）。
func runSpec(args []string) int {
	fs := flag.NewFlagSet("spec", flag.ContinueOnError)
	file := fs.String("file", "", "OpenAPI 3.x / Swagger 2.0 文档（YAML 或 JSON）")
	asYAML := fs.Bool("yaml", false, "只输出 capabilities: 段（stdout 是可直接存成 capabilities 文件的纯数据）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *file == "" {
		fmt.Fprintln(os.Stderr, "spec: 缺少 --file <openapi.yaml|swagger.json>")
		return 2
	}
	idx, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spec: "+err.Error())
		return 2
	}
	decl, derr := idx.declare()
	if derr != nil {
		fmt.Fprintln(os.Stderr, "spec: "+derr.Error())
		return 2
	}

	if *asYAML {
		// 只输出 `capabilities:` 这一段：它就是 capabilities 文件的内容，也可以直接
		// 内联到 instance 的 `capabilities:` 下。两个 config 键（spec / spec_sha256）
		// 走 stderr 提示——stdout 只能是能直接落盘的数据。字节形态由 sdk/declare 定死，
		// 与 gRPC 插件的 `spec --yaml` 逐字同形（ADR-130）。
		fmt.Print(decl.YAML())
		fmt.Fprintf(os.Stderr, "把上面这段存成文件（建议 %s），实例里写 capabilities_file: <该文件>，\n"+
			"并在实例的 config 里加上 spec: %q、spec_sha256: %q。\n",
			strings.TrimSuffix(*file, path.Ext(*file))+".capabilities.yaml", decl.SpecFile, decl.SpecSHA256)
		return 0
	}
	out, merr := decl.JSON()
	if merr != nil {
		fmt.Fprintln(os.Stderr, "spec: "+merr.Error())
		return 1
	}
	fmt.Println(string(out))
	return 0
}
