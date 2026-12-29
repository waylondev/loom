// OpenAPI / Swagger → 能力声明（ADR-125）。
//
// 这个特性只做三件事，都是**数据变换**，没有第四件：
//  1. 把一份 spec 读成一张 operation 索引（method + path 模板 + 参数 + body）；
//  2. 把索引投影成"能力声明"（入参 JSON Schema / 出参 schema / 是否写），交给宿主
//     长出命令树——宿主不知道 OpenAPI 是什么，它只收到 `http.<operationId>` 及其 schema；
//  3. 调用期把 `http.<operationId>` 的扁平参数还原成一次请求，复用 http.get/send 的
//     同一条传输（`instance.do`）。
//
// 刻意**不**做的事：
//   - 不把响应按 spec 的 schema 解析成"类型化结果"。响应体是原文透传（ADR-088），
//     给一份"看起来结构化的副本"等于让 agent 在两份事实里挑一个；
//   - 不把 requestBody 的属性展开成 flag。body 是 `--body` 原文，插件不重编码、不补默认值；
//   - 不因为是 spec 里的 operation 就假定它安全或危险（§1.1）：write 只是审计分类，
//     能不能写由目标系统决定。
//
// 本文件 = 第 1 件事：spec 文本 → operation 索引。声明投影见 openapi_declare.go，
// 调用期还原见 openapi_invoke.go。三个文件按"读 / 声明 / 调用"这条线切，是为了让
// 每一段都能一口气读完（合起来 700+ 行，过不了 §6.2 的 400 行线）。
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
	"gopkg.in/yaml.v3"
)

// opParam 是 operation 的一个参数（已归一化：flag 名 snake_case，线上名保持原样）。
type opParam struct {
	Flag     string         // CLI/schema 键（snake_case；宿主把它变成 --kebab-case）
	Wire     string         // 线上名（查询键 / 路径占位符 / 头名），保持 spec 原样
	In       string         // path | query | header | cookie
	Required bool           // spec 声明 required（路径参数一律必填）
	Schema   map[string]any // 已裁剪的 draft-07 片段（type/description/enum/default/items）
}

// specOp 是一个可调用 operation。
type specOp struct {
	Cap        string
	Leaf       string
	Method     string
	Path       string // 原样模板：/pet/{petId}
	Params     []opParam
	HasBody    bool
	BodyCT     string // requestBody 的首个 content-type（无则空）
	Summary    string
	Deprecated bool
}

// specIndex 是一份 spec 的 operation 索引（按 leaf 去重后的结果）。
type specIndex struct {
	File   string
	SHA256 string
	Ops    map[string]*specOp // leaf → op
	Order  []string           // 声明顺序（输出确定性）
}

// loadSpec 读 spec 文件并建立索引。path 必须已存在；读失败/解析失败都是调用方要看
// 的错误——不做"没有就当空 spec"的降级。
func loadSpec(path string) (*specIndex, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, types.E(types.ErrGeneric, "读 spec 文件失败: "+err.Error())
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, types.E(types.ErrGeneric, "解析 spec 失败（YAML/JSON）: "+err.Error())
	}
	if doc == nil {
		return nil, types.E(types.ErrGeneric, "spec 是空的: "+path)
	}
	sum := sha256.Sum256(b)
	// 声明里带**绝对**路径：它会被原样抄进 instance.config.spec，而那个路径是相对
	// 进程 cwd 解析的——从别的目录敲命令就找不到 spec 了（ADR-126）。
	declPath := path
	if abs, aerr := filepath.Abs(path); aerr == nil {
		declPath = abs
	}
	idx := &specIndex{File: declPath, SHA256: hex.EncodeToString(sum[:]), Ops: map[string]*specOp{}}
	if err := idx.build(doc); err != nil {
		return nil, err
	}
	if len(idx.Ops) == 0 {
		return nil, types.E(types.ErrGeneric,
			"spec 里没有任何 operation（既不是 OpenAPI 3.x 的 paths 也不是 Swagger 2.0 的 paths）: "+path)
	}
	return idx, nil
}

// build 遍历 paths，把每个 method 变成一个 op。
func (si *specIndex) build(doc map[string]any) error {
	paths, _ := doc["paths"].(map[string]any)
	if paths == nil {
		// Swagger 2.0 也是 paths，所以这里就是"没有 paths"本身。
		return types.E(types.ErrGeneric, "spec 缺少 paths 段")
	}
	// 路径按字典序遍历：命令树与声明的顺序必须确定，不能取决于 YAML 书写顺序
	// （同名 operationId 的冲突处理依赖"先到先得"，顺序漂移会让结果漂移）。
	keys := make([]string, 0, len(paths))
	for k := range paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	docConsumes := firstString(doc["consumes"]) // Swagger 2.0 根级 consumes（operation 级可覆盖）
	// Swagger 2.0 的 basePath 是**路径的一部分**（OAS3 用 servers，那个归 base_url）：
	// 不拼上去，整份 spec 的请求都会少一层前缀，打到 404 上还以为是权限问题（ADR-126）。
	basePath := ""
	if str(doc["swagger"]) != "" {
		basePath = strings.TrimSuffix(strings.TrimSpace(str(doc["basePath"])), "/")
	}
	usedLeaf := map[string]string{} // leaf → 来源（"GET /pet/{petId}"），冲突时报错
	for _, key := range keys {
		rawPath := basePath + key
		item, _ := paths[key].(map[string]any)
		if item == nil {
			continue
		}
		// path item 也可以是 $ref（OAS3 的 pathItems 复用、Swagger 的公共路径）：
		// 不跟进去等于整条路径静默消失。
		item = si.deref(doc, item)
		pathParams, err := si.params(doc, item["parameters"])
		if err != nil {
			return err
		}
		for _, method := range httpMethods {
			body, ok := item[method]
			if !ok {
				continue
			}
			opNode, _ := body.(map[string]any)
			if opNode == nil {
				continue
			}
			op, err := si.buildOp(doc, method, rawPath, pathParams, docConsumes, opNode)
			if err != nil {
				return err
			}
			if prev, dup := usedLeaf[op.Leaf]; dup {
				return types.E(types.ErrGeneric, fmt.Sprintf(
					"operationId 冲突：%s 与 %s 都叫 %q（spec 里 operationId 必须唯一，否则命令名指向不了确定的请求）",
					prev, strings.ToUpper(method)+" "+rawPath, op.Leaf))
			}
			usedLeaf[op.Leaf] = strings.ToUpper(method) + " " + rawPath
			si.Ops[op.Leaf] = op
			si.Order = append(si.Order, op.Leaf)
		}
	}
	return nil
}

var httpMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// buildOp 组装单个 operation。
func (si *specIndex) buildOp(doc map[string]any, method, rawPath string, pathParams []opParam,
	docConsumes string, node map[string]any) (*specOp, error) {
	leaf := strings.TrimSpace(str(node["operationId"]))
	if leaf == "" {
		leaf = deriveLeaf(method, rawPath)
	}
	leaf = sanitizeLeaf(leaf)
	op := &specOp{
		Cap:     "http." + leaf,
		Leaf:    leaf,
		Method:  strings.ToUpper(method),
		Path:    rawPath,
		Summary: opTitle(node),
	}
	if d, _ := node["deprecated"].(bool); d {
		op.Deprecated = true
	}
	// 参数：路径级在前、operation 级覆盖（spec 规定同名同位置以后者为准）。
	opParams, err := si.params(doc, node["parameters"])
	if err != nil {
		return nil, err
	}
	op.Params = mergeParams(pathParams, opParams)
	// 同名参数落在**不同位置**（k8s 的 `/pods/{name}/proxy/{path}` 里 query 与 path 各有一个
	// `path`）：flag 只有一个，必须区分，否则整份文档报废。
	// 规则：按位置**优先级**保留短名（path > query > header > cookie），其余按位置加前缀
	// （`query_path` / `header_x`）。同一个位置内的重名仍是真歧义，留给 declare 报错。
	{
		count := map[string]int{}
		for _, p := range op.Params {
			count[p.Flag]++
		}
		dup := false
		for _, n := range count {
			if n > 1 {
				dup = true
			}
		}
		if dup {
			for name := range count {
				if count[name] < 2 {
					continue
				}
				keep := "" // 保留短名的那一格
				for _, loc := range []string{"path", "query", "header", "cookie"} {
					for i := range op.Params {
						if op.Params[i].Flag == name && op.Params[i].In == loc {
							keep = loc
						}
					}
					if keep != "" {
						break
					}
				}
				for i := range op.Params {
					p := &op.Params[i]
					if p.Flag != name || p.In == keep {
						continue
					}
					p.Flag = p.In + "_" + name
					note := "同名参数在不同位置：位置 " + p.In + "（与另一处的同名参数区分，线上名仍是 " + p.Wire + "）"
					if prev, _ := p.Schema["description"].(string); prev != "" {
						note = prev + "；" + note
					}
					p.Schema = cloneSchema(p.Schema)
					p.Schema["description"] = note
				}
			}
		}
	}
	for i := range op.Params {
		if op.Params[i].In == "path" {
			op.Params[i].Required = true // spec 要求 path 参数必填；写成 false 也不信
		}
	}
	// requestBody：OpenAPI 3 是 requestBody.content；Swagger 2 是 in:body 参数。
	if rb, ok := node["requestBody"].(map[string]any); ok {
		rb = si.deref(doc, rb)
		op.HasBody = true
		op.BodyCT = firstContentType(rb["content"])
	} else {
		for _, p := range op.Params {
			if p.In == "body" {
				op.HasBody = true
				break
			}
		}
		// body 参数不投影成 flag（body 走 --body 原文），从参数表里摘掉。
		kept := op.Params[:0]
		for _, p := range op.Params {
			if p.In != "body" {
				kept = append(kept, p)
			}
		}
		op.Params = kept
		if op.HasBody {
			// operation 级 consumes 优先，其次根级（Swagger 2.0 两处都允许）。
			op.BodyCT = firstString(node["consumes"])
			if op.BodyCT == "" {
				op.BodyCT = docConsumes
			}
		}
	}
	return op, nil
}

// cloneSchema 浅拷贝一份 schema 片段（改名时要在 description 上追加说明，不能改到别处共享的 map）。
func cloneSchema(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// params 把 spec 的 parameters 数组解析成 opParam 列表（展开 $ref、裁掉保留字）。
func (si *specIndex) params(doc map[string]any, raw any) ([]opParam, error) {
	list, _ := raw.([]any)
	out := make([]opParam, 0, len(list))
	for _, e := range list {
		node, _ := e.(map[string]any)
		if node == nil {
			continue
		}
		node = si.deref(doc, node)
		in := str(node["in"])
		wire := str(node["name"])
		if in == "" || wire == "" {
			// 解析不出 in/name 只有两种情况：不是参数对象，或者参数本身是**非本地**
			// $ref（deref 刻意不跟外链）。后者必须报错：静默跳过等于声明里少一个
			// flag——agent 会以为自己已经把某个必填参数传过去了。
			if ref := str(node["$ref"]); ref != "" {
				return nil, types.E(types.ErrGeneric, fmt.Sprintf(
					"参数 $ref 只支持本地引用（#/...），无法解析 %q；把它内联进 spec，或用打包过的 spec", ref))
			}
			continue
		}
		schema, _ := node["schema"].(map[string]any)
		if schema == nil {
			// Swagger 2 的非 body 参数把 type 直接写在参数对象上；OpenAPI 3 的
			// content 形态（少见）取第一个 content-type 的 schema。
			if c, ok := node["content"].(map[string]any); ok {
				schema = firstContentSchema(c)
			} else {
				schema = map[string]any{}
				for _, k := range []string{"type", "format", "items", "enum", "default", "description"} {
					if v, ok := node[k]; ok {
						schema[k] = v
					}
				}
			}
		}
		schema = si.deref(doc, schema)
		// 参数名与通用请求修饰（--query / --headers / --body …）撞名时**不静默丢参、
		// 也不让整份第三方 spec 卡死**：给参数加一个位置前缀 `p_`（help 里写明原参数名）。
		// 厂商 spec 改不了，拒绝对 Jira 这种 300+ operation 的官方文档等于不可用（ADR-133）。
		flag := snake(wire)
		renamed := false
		if genericProps[flag] != "" {
			flag = "p_" + flag
			renamed = true
		}
		p := opParam{
			Flag:     flag,
			Wire:     wire,
			In:       in,
			Required: truthy(node["required"]),
			Schema:   trimSchema(schema),
		}
		if d, _ := node["description"].(string); d != "" && p.Schema["description"] == nil {
			p.Schema["description"] = firstLine(d)
		}
		if truthy(node["deprecated"]) {
			// 参数级废弃同样照实标注：spec 里同时留着 oldName 与 newName 时，
			// 不标注 agent 就会一直用老的那个。
			if prev, _ := p.Schema["description"].(string); prev != "" {
				p.Schema["description"] = "【已废弃】" + prev
			} else {
				p.Schema["description"] = "【已废弃】（spec 标记该参数为 deprecated）"
			}
		}
		if renamed {
			note := "原参数名 " + wire + "（与通用请求修饰 --" + strings.ReplaceAll(strings.TrimPrefix(flag, "p_"), "_", "-") +
				" 撞名，按位置加 p_ 前缀；线上仍发 " + wire + "）"
			if prev, _ := p.Schema["description"].(string); prev != "" {
				note = prev + "；" + note
			}
			p.Schema["description"] = note
		}
		out = append(out, p)
	}
	return out, nil
}

// mergeParams 合并路径级与 operation 级参数（同 in+wire 后者覆盖）。
func mergeParams(base, over []opParam) []opParam {
	out := append([]opParam{}, base...)
	for _, o := range over {
		replaced := false
		for i := range out {
			if out[i].In == o.In && out[i].Wire == o.Wire {
				out[i] = o
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, o)
		}
	}
	return out
}

// deref 跟随本地 $ref（#/...）。只认本地指针：远程引用会让"一份 spec"变成
// "一次网络抓取"，那是另一个决定（也不该在命令树的构建路径上发生）。
func (si *specIndex) deref(doc map[string]any, node map[string]any) map[string]any {
	for depth := 0; depth < 16; depth++ {
		ref := str(node["$ref"])
		if ref == "" {
			return node
		}
		if !strings.HasPrefix(ref, "#/") {
			// 外链：保留原样（不解析、不请求）。schema 会退化成"自由对象"，
			// 这在声明面上是诚实的——我们不假装知道它长什么样。
			return node
		}
		cur := any(doc)
		for _, seg := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
			m, ok := cur.(map[string]any)
			if !ok {
				return node
			}
			cur, ok = m[seg]
			if !ok {
				return node
			}
		}
		next, ok := cur.(map[string]any)
		if !ok {
			return node
		}
		node = next
	}
	return node
}

// trimSchema 只留 flag 生成与 help 需要的键。
//
// 不做"补全"：spec 没说的类型就是没有类型，声明里也不写——宿主据此把该参数当
// 字符串处理，而不是由我们猜一个"大概像整数"。
func trimSchema(s map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"type", "description", "enum", "default", "format", "items"} {
		if v, ok := s[k]; ok {
			out[k] = v
		}
	}
	if t, _ := out["type"].(string); t == "" {
		out["type"] = "string" // draft-07 里"无类型"对 CLI 无意义；字符串是最保守的承载
	}
	if t, _ := out["type"].(string); t == "array" {
		items, _ := out["items"].(map[string]any)
		out["items"] = trimSchema(items)
	}
	// 对象参数走 JSON 文本（与宿主 object 入参口径一致）：不展开属性，也不假装知道
	// 它的键——展开就等于替用户决定"这个字段应该是个 flag"。
	return out
}

// ---- 声明投影 ----
