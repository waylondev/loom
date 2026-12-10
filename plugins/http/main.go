// 插件入口：manifest 自述（validate 子命令）+ go-plugin 服务端（ADR-041/047）。
//
// 声明面是**唯一事实源**：宿主用它的 capabilities 生成命令树、用 config_schemas
// 生成 flag、用 output_schemas 做运行期对账（ADR-044）。改实现必须同步改这里，
// 否则插件自己 main_test.go 的 TestOutputSchemasMatchInvoke 先红。
package main

import (
	"encoding/json"
	"fmt"
	"os"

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
		Capabilities: []string{"http.get", "http.send"},
		ConfigSchemas: map[string]json.RawMessage{
			"http.get": json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "相对 base_url 的路径（以 / 开头，不能含 scheme）；可带 ?k=v 查询串，会解析进 query 而不是编码进路径"},
    "query": {"type": "object", "description": "查询参数（JSON 对象；值为字符串/数字/布尔或它们的数组）"},
    "headers": {"type": "object", "description": "附加请求头（JSON 对象）"},
    "max_bytes": {"type": "integer", "default": 1048576, "description": "响应体读取上限（字节）；超出时 truncated=true 并给 warnings，0 表示不截断（下载资产/校验摘要时用）"}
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
    "body": {"type": "string", "description": "请求体原文（不重新编码；JSON 请自带引号与转义）"},
    "content_type": {"type": "string", "description": "请求 Content-Type；缺省且有 body 时按 application/json"},
    "max_bytes": {"type": "integer", "default": 1048576, "description": "响应体读取上限（字节）；超出时 truncated=true 并给 warnings，0 表示不截断（下载资产/校验摘要时用）"}
  },
  "required": ["method", "path"],
  "additionalProperties": false
}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"http.get":  httpOutputSchema,
			"http.send": httpOutputSchema,
		},
		// 写审计分类（ADR-043）：GET 与 send 拆开，方法语义在**声明面**上分好，
		// 而不是让宿主去 if method == "POST"。
		WriteCapabilities: []string{"http.send"},
	}
}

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
      "required": ["method", "url"]}
  },
  "required": ["status", "headers", "body", "encoding", "size", "truncated", "bytes_total", "request"]
}`)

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
		SDKVersion: types.SDKVersion,
	}, map[string]any{
		// 通配挂载：HTTP 无连接状态，任何 instance 名都应由同一实现按自己的配置服务。
		"*": &impl{insts: map[string]*instance{}},
	})
}
