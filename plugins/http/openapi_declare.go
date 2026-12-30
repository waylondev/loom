// 第 2 件事：operation 索引 → 能力声明（入参/出参 JSON Schema + 是否写）。
//
// 这里是"一份 spec 长出一棵命令树"的**唯一**落点：宿主只拿到 `http.<name>` 及其
// schema，永远不知道 method/path 的存在（ADR-125）。
package main

import (
	"encoding/json"
	"fmt"

	"github.com/waylondev/loom/sdk/declare"
	"github.com/waylondev/loom/sdk/types"
)

// reservedCap 是"不能由 spec 顶替"的内建能力名：它们的审计分类（read/write）
// 写死在 ADR-059 的能力面上，顶替等于让审计分类与真实方法脱钩（ADR-126）。
var reservedCap = map[string]bool{"http.get": true, "http.send": true}

// genericProps 是每条 spec 派生能力都会挂上的通用请求修饰（同名的 spec 参数
// 会被它盖掉，只留一个 flag——那是静默丢参，必须拒绝）。
var genericProps = map[string]string{
	"query":        "--query（附加查询参数）",
	"headers":      "--headers（附加请求头）",
	"body":         "--body（请求体原文）",
	"form":         "--form（urlencoded 表单，ADR-138）",
	"multipart":    "--multipart（multipart/form-data，ADR-138）",
	"content_type": "--content-type（请求 Content-Type）",
	"max_bytes":    "--max-bytes（响应读取上限）",
	"dry_run":      "--dry-run（只算请求不发网络）",
}

// declaration 是 `spec` 子命令的输出（宿主与用户都只读这一份）。
//
// 形状的唯一事实源在 sdk/declare（ADR-130）：与 gRPC 插件共用同一份结构、同一份 YAML 字节。
// 两个协议各抄一遍的代价不是几行代码，而是产物会分叉（此前一个走 yaml 库编块状、
// 一个手写内联 JSON，两份"同形"的文件 diff 起来全不一样）。
type (
	declaration    = declare.Declaration
	capabilityDecl = declare.Capability
)

// InstanceConfig 的用途补充（字段在 declare.Declaration 里）：
// 建议写进 instance.config 的两个键（绝对路径 + 摘要），插件在 Connect 时用它核对
// "声明的 operation 与磁盘上的 spec 是否是同一份"。

// declare 把索引投影成能力声明。
//
// 出参 schema 复用 http.get/send 那一份（`httpOutputSchema`）：spec 派生的能力与手写
// 能力走**同一条**传输与同一个信封，出参形状当然只能是同一个——响应原文 + status +
// headers + size。这不是"懒得想"，是 ADR-088 的直接后果。
func (si *specIndex) declare() (declaration, error) {
	var outSchema map[string]any
	_ = json.Unmarshal(httpOutputSchema, &outSchema)

	d := declaration{
		SpecFile:       si.File,
		SpecSHA256:     si.SHA256,
		Capabilities:   map[string]capabilityDecl{},
		InstanceConfig: map[string]string{"spec": si.File, "spec_sha256": si.SHA256},
	}
	for _, leaf := range si.Order {
		op := si.Ops[leaf]
		// 与插件自己的声明面撞名：`http.get` / `http.send` 是写审计分类锚定的两个
		// 内建能力（ADR-043/059）。同名声明不会被"合并"成更强的东西——宿主会把它当
		// 同一能力的另一个变体，于是 `--path` 被划给"兄弟插件"，内建能力当场失效，
		// 而错误信息读起来像调用方写错了 flag（ADR-126）。
		if reservedCap[op.Cap] {
			return d, types.E(types.ErrBadArgument, fmt.Sprintf(
				"operationId 派生出 %q，与 http 插件的内建能力同名；请给该 operation 一个别的 operationId（内建能力名不能由 spec 顶替）",
				op.Cap))
		}
		props := map[string]any{}
		required := []string{}
		for _, p := range op.Params {
			// 两个参数归一后同名（query 的 id + header 的 id）：flag 只有一个，
			// 无论保留哪一个，另一个都会在命令面上消失——而"少了一个参数"在
			// agent 眼里等于"这个 API 不需要它"（ADR-126）。拒绝，让它改名。
			if prev, dup := props[p.Flag]; dup {
				_ = prev
				return d, types.E(types.ErrBadArgument, fmt.Sprintf(
					"%s: 两个参数归一后都叫 %q（%s 里 %s 与另一处同名）；命令行 flag 只有一个，请用 operation 级 parameters 覆盖或改 spec",
					op.Cap, p.Flag, op.Method+" "+op.Path, p.In))
			}
			if genericProps[p.Flag] != "" {
				return d, types.E(types.ErrBadArgument, fmt.Sprintf(
					"%s: 参数名 %q 与通用请求修饰 %s 冲突（那是每个 spec 派生能力都带的旋钮）；请换一个参数名",
					op.Cap, p.Flag, genericProps[p.Flag]))
			}
			props[p.Flag] = p.Schema
			if p.Required {
				required = append(required, p.Flag)
			}
		}
		// 三个通用请求修饰：spec 没写也能用（它们不是"新增能力"，是把已有请求能力的
		// 旋钮透出来）。query/headers 与具名参数冲突时由运行期报错，不静默取舍。
		props["query"] = map[string]any{"type": "object", "description": "附加查询参数（JSON 对象）"}
		props["headers"] = map[string]any{"type": "object", "description": "附加请求头（JSON 对象）"}
		props["dry_run"] = map[string]any{"type": "boolean", "description": "只计算请求并回显（method/url/头名/body 字节数），不发网络"}
		if op.HasBody {
			props["body"] = map[string]any{
				"type":        "string",
				"description": "请求体原文（不重新编码；JSON 请自带引号与转义）。与 form/multipart 互斥",
			}
			// 上传类接口（Jira/Confluence 附件、Nexus 构件）在 spec 里就是 multipart：
			// spec 派生能力与手写能力走同一条传输，三种请求体形态必须一视同仁（ADR-138）。
			props["form"] = map[string]any{
				"type":        "object",
				"description": "application/x-www-form-urlencoded 表单（JSON 对象；值为标量或标量数组）。与 body/multipart 互斥",
			}
			props["multipart"] = map[string]any{
				"type":        "object",
				"description": "multipart/form-data：键是字段名，值是标量（文本段）或 {file: \"<本地路径>\"}（文件段，可带 filename / content_type）。与 body/form 互斥；整体上限 64 MiB",
			}
			if op.BodyCT != "" {
				props["content_type"] = map[string]any{
					"type":        "string",
					"description": "请求 Content-Type（spec 声明为 " + op.BodyCT + "；缺省按 spec）",
				}
			}
		}
		props["max_bytes"] = map[string]any{
			"type":        "integer",
			"default":     1048576,
			"description": "响应体读取上限（字节）；0 表示不截断",
		}
		d.Capabilities[op.Cap] = capabilityDecl{
			Input: map[string]any{
				"type":                 "object",
				"properties":           props,
				"required":             required,
				"additionalProperties": false,
			},
			Output: outSchema,
			// 写分类：GET/HEAD/OPTIONS 是读；其余按写（审计分类，不是授权）。
			Write: op.Method != "GET" && op.Method != "HEAD" && op.Method != "OPTIONS",
			// 人话与废弃标记（ADR-136）：spec 里写着，就照搬给宿主——spec 派生的一千多个
			// 命令在此之前在 help 里只是"能力名复读"，agent 只能靠名字猜用途。
			Description: op.Summary,
			Deprecated:  op.Deprecated,
		}
	}
	return d, nil
}
