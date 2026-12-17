// 第 2 件事：operation 索引 → 能力声明（入参/出参 JSON Schema + 是否写）。
//
// 这里是"一份 spec 长出一棵命令树"的**唯一**落点：宿主只拿到 `http.<name>` 及其
// schema，永远不知道 method/path 的存在（ADR-125）。
package main

import "encoding/json"

// declaration 是 `spec` 子命令的输出（宿主与用户都只读这一份）。
type declaration struct {
	SpecFile     string                    `json:"spec_file"`
	SpecSHA256   string                    `json:"spec_sha256"`
	Capabilities map[string]capabilityDecl `json:"capabilities"`
	// InstanceConfig 是建议写进 instance.config 的两个键（绝对路径 + 摘要）：
	// 插件在 Connect 时用它核对"声明的 operation 与磁盘上的 spec 是否是同一份"。
	InstanceConfig map[string]string `json:"instance_config"`
}

type capabilityDecl struct {
	Input  map[string]any `json:"input,omitempty"`
	Output map[string]any `json:"output,omitempty"`
	Write  bool           `json:"write,omitempty"`
}

// declare 把索引投影成能力声明。
//
// 出参 schema 复用 http.get/send 那一份（`httpOutputSchema`）：spec 派生的能力与手写
// 能力走**同一条**传输与同一个信封，出参形状当然只能是同一个——响应原文 + status +
// headers + size。这不是"懒得想"，是 ADR-088 的直接后果。
func (si *specIndex) declare() declaration {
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
		props := map[string]any{}
		required := []string{}
		for _, p := range op.Params {
			props[p.Flag] = p.Schema
			if p.Required {
				required = append(required, p.Flag)
			}
		}
		// 三个通用请求修饰：spec 没写也能用（它们不是"新增能力"，是把已有请求能力的
		// 旋钮透出来）。query/headers 与具名参数冲突时由运行期报错，不静默取舍。
		props["query"] = map[string]any{"type": "object", "description": "附加查询参数（JSON 对象）"}
		props["headers"] = map[string]any{"type": "object", "description": "附加请求头（JSON 对象）"}
		if op.HasBody {
			props["body"] = map[string]any{
				"type":        "string",
				"description": "请求体原文（不重新编码；JSON 请自带引号与转义）",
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
		}
	}
	return d
}
