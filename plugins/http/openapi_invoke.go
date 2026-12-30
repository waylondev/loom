// OpenAPI / Swagger → 能力声明（ADR-125）。
//
// 这个文件只做三件事，都是**数据变换**，没有第四件：
//  1. 把一份 spec 读成一张 operation 索引（method + path 模板 + 参数 + body）；
//  2. 把索引投影成"能力声明"（入参 JSON Schema / 出参 schema / 是否写），交给宿主
//     生成长命令树——宿主不知道 OpenAPI 是什么，它只收到 `http.<operationId>`
//     及其 schema；
//  3. 调用期把 `http.<operationId>` 的扁平参数还原成一次请求，复用 http.get/send 的
//     同一条传输（`instance.do`）。
//
// 刻意**不**做的事：
//   - 不把响应按 spec 的 schema 解析成"类型化结果"。响应体是原文透传（ADR-088），
//     给一份"看起来结构化的副本"等于让 agent 在两份事实里挑一个；
//   - 不扩写 requestBody 的属性成 flag。body 是 `--body` 原文，插件不重编码、不补默认值；
//   - 不因为是 spec 里的 operation 就假定它安全或危险（§1.1）：write 只是审计分类，
//     能不能写由目标系统决定。
//
// 本文件 = 第 3 件事：能力调用 → 一次真实请求（路径占位、query/header/cookie、body）。
// 不重编码 body、不按 response schema 解析响应：请求原文交给传输层，响应原文交回 agent。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/waylondev/loom/sdk/types"
)

// invokeOp 执行一个 spec 派生的能力：构造请求（buildSpecRequest）+ 走同一条传输。
func (in *instance) invokeOp(ctx context.Context, op *specOp, params map[string]any) (any, error) {
	send, err := in.buildSpecRequest(op, params)
	if err != nil {
		return nil, err
	}
	return in.do(ctx, op.Method, send)
}

// buildSpecRequest 把扁平参数还原成 `instance.do` 认识的请求描述。
//
// 参数还原规则只有三条：路径占位符替换（PathEscape）、具名参数进 query/header/cookie、
// body 原样。任何"两处都写了同一个键"的情况一律报错——静默取舍会让 agent 以为自己
// 发出去的是 A。
func (in *instance) buildSpecRequest(op *specOp, params map[string]any) (map[string]any, error) {
	path := op.Path
	query := map[string]any{}
	headers := map[string]any{}
	cookies := []string{}

	extraQuery, err := objParam(params, "query")
	if err != nil {
		return nil, err
	}
	extraHeaders, err := objParam(params, "headers")
	if err != nil {
		return nil, err
	}

	for _, p := range op.Params {
		v, ok := params[p.Flag]
		if !ok || v == nil {
			if p.Required && p.In == "path" {
				return nil, types.E(types.ErrBadArgument,
					"缺少路径参数 --"+strings.ReplaceAll(p.Flag, "_", "-")+"（"+op.Method+" "+op.Path+"）")
			}
			continue
		}
		switch p.In {
		case "path":
			s, serr := scalarString(v)
			if serr != nil {
				return nil, types.E(types.ErrBadArgument, "参数 "+p.Flag+": "+serr.Error())
			}
			// 值原样代入，**不预先转义**：传输层写的是 url.URL.Path（已解码形态），
			// 由 net/url 统一编码。这里再 PathEscape 一次会变成双重编码——
			// `a b` 会发成 `/pets/a%2520b`，服务端解码得到字面量 `a%20b`，
			// 请求落到另一个资源上，而且看起来一切正常（ADR-126）。
			// 代价是这三个字符必须拒绝：它们会改变 URL 的结构，而不是值的内容。
			if bad := pathSepChar(s); bad != 0 {
				return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
					"参数 %s 的值不能包含 %q（它会被拼进路径，%q 会改变请求指向的资源）: %s",
					p.Flag, string(bad), string(bad), s))
			}
			path = strings.ReplaceAll(path, "{"+p.Wire+"}", s)
		case "query":
			if _, dup := extraQuery[p.Wire]; dup {
				return nil, types.E(types.ErrBadArgument,
					"查询参数 "+p.Wire+" 同时出现在具名参数与 --query 里（请只写一处）")
			}
			query[p.Wire] = v
		case "header":
			if _, dup := extraHeaders[p.Wire]; dup {
				return nil, types.E(types.ErrBadArgument,
					"请求头 "+p.Wire+" 同时出现在具名参数与 --headers 里（请只写一处）")
			}
			headers[p.Wire] = v
		case "cookie":
			s, serr := scalarString(v)
			if serr != nil {
				return nil, types.E(types.ErrBadArgument, "参数 "+p.Flag+": "+serr.Error())
			}
			// Cookie 是 `; ` 分隔的多条 KV：值里带分隔符等于悄悄多发一条 cookie，
			// 控制字符则会被传输层拒绝（但报错点离调用方很远）。在这里说清楚。
			if bad := cookieBadChar(s); bad != 0 {
				return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
					"参数 %s 的值不能包含 %q（cookie 值里它会切开另一条 cookie）", p.Flag, string(bad)))
			}
			cookies = append(cookies, p.Wire+"="+s)
		}
	}
	// spec 里声明了但没给的路径占位符：留下 {x} 会把请求打到字面量路径上（404 且原因不显）。
	if strings.Contains(path, "{") {
		return nil, types.E(types.ErrBadArgument,
			"路径模板还有未代入的占位符: "+path+"（该 operation 的参数声明与 spec 不一致）")
	}
	for k, v := range extraQuery {
		query[k] = v
	}
	for k, v := range extraHeaders {
		headers[k] = v
	}
	if len(cookies) > 0 {
		// Cookie 与其它头同名同规矩：两处都写就是"同一事实两个来源"，报错而不是替
		// agent 拼成 "a=b; c=d"（agent 以为发出去的是自己那一份）。
		if prev, ok := headers["Cookie"].(string); ok && prev != "" {
			return nil, types.E(types.ErrBadArgument,
				"Cookie 同时来自 cookie 参数与 --headers（请只写一处）")
		}
		headers["Cookie"] = strings.Join(cookies, "; ")
	}

	send := map[string]any{"path": path}
	if len(query) > 0 {
		send["query"] = query
	}
	if len(headers) > 0 {
		send["headers"] = headers
	}
	if b, _ := params["body"].(string); b != "" {
		if !op.HasBody {
			// 不静默丢弃：agent 会以为发过了（与 http.get 拒 body 同一条规矩）。
			return nil, types.E(types.ErrBadArgument,
				op.Cap+" 在 spec 里没有 requestBody，不接受 --body")
		}
		send["body"] = b
	}
	// 表单与 multipart（ADR-138）跟着能力走：spec 没有 requestBody 的 operation 一样拒收，
	// 理由与 --body 相同——"flag 被静默吞掉"比报错更难查。
	for _, k := range []string{"form", "multipart"} {
		nonEmpty := false
		switch t := params[k].(type) {
		case map[string]any:
			nonEmpty = len(t) > 0
		case string:
			nonEmpty = strings.TrimSpace(t) != "" && strings.TrimSpace(t) != "{}"
		}
		if !nonEmpty {
			continue
		}
		if !op.HasBody {
			return nil, types.E(types.ErrBadArgument,
				op.Cap+" 在 spec 里没有 requestBody，不接受 --"+k)
		}
		send[k] = params[k]
	}
	// Content-Type 与请求体形态的归属：form/multipart 自己带着编码方式（boundary 也在里面），
	// 此时不再塞 spec 的 content-type——否则驱动的互斥校验会把"spec 说这是 multipart"
	// 误判成"调用方又给了一个 content_type"（ADR-138）。
	shapeGiven := false
	for _, k := range []string{"form", "multipart"} {
		switch t := params[k].(type) {
		case map[string]any:
			shapeGiven = shapeGiven || len(t) > 0
		case string:
			t = strings.TrimSpace(t)
			shapeGiven = shapeGiven || (t != "" && t != "{}")
		}
	}
	if ct, _ := params["content_type"].(string); ct != "" && !shapeGiven {
		send["content_type"] = ct
	} else if op.HasBody && op.BodyCT != "" && !shapeGiven {
		send["content_type"] = op.BodyCT
	}
	if mb, ok := params["max_bytes"]; ok && mb != nil {
		send["max_bytes"] = mb
	}
	if dr, ok := params["dry_run"]; ok && dr != nil {
		// 通用请求修饰必须跟着走：send 是新构造的 map，漏掉它 = "flag 被静默吞掉"，
		// 而静默吞掉的正是"别发网络"这个意图（ADR-135 的第一条教训）。
		send["dry_run"] = dr
	}
	return send, nil
}

// objParam 取一个 object 形态的参数（宿主已把 JSON 文本还原成 map；字符串再兜一层）。
func objParam(params map[string]any, key string) (map[string]any, error) {
	raw, ok := params[key]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	switch t := raw.(type) {
	case map[string]any:
		return t, nil
	case string:
		if strings.TrimSpace(t) == "" {
			return map[string]any{}, nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(t), &m); err != nil {
			return nil, types.E(types.ErrBadArgument, "--"+key+" 不是合法 JSON 对象: "+err.Error())
		}
		if m == nil {
			return map[string]any{}, nil
		}
		return m, nil
	}
	return nil, types.E(types.ErrBadArgument, "--"+key+" 必须是 JSON 对象")
}

// scalarString 把标量参数转成字符串（数组/对象在这里没有线上语义）。
func scalarString(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case int:
		return strconv.Itoa(t), nil
	case int64:
		return strconv.FormatInt(t, 10), nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	}
	return "", fmt.Errorf("不接受 %T（该位置只接受标量）", v)
}

// pathSepChar 返回第一个会改变 URL **结构**的字符（0 = 安全）。
//
// 路径参数的值只需要"是值"，不需要"带结构"：`/` 会多切一段、`?` 会被传输层当成
// 查询串起点、`#` 从不发给服务端。转义它们等于让调用方以为发出去的是 A、实际落到 B，
// 所以拒绝并说清楚（ADR-126）。
func pathSepChar(s string) rune {
	for _, r := range s {
		if r == '/' || r == '?' || r == '#' || r == 0 || r == '\r' || r == '\n' {
			return r
		}
	}
	return 0
}

// cookieBadChar 返回 cookie 值里的非法字符（`;` 切分 cookie、控制字符无线上语义）。
func cookieBadChar(s string) rune {
	for _, r := range s {
		if r == ';' || r == ',' || r == 0 || r == '\r' || r == '\n' {
			return r
		}
	}
	return 0
}

// ---- 小工具 ----

func str(v any) string { s, _ := v.(string); return s }

// opTitle 取一条 operation 的"人话标题"（ADR-136）：summary 优先；大量 spec（尤其
// Swagger 2）只有 description，那时取首行。截到 120 个字符——help 里一行说明要能占
// 一行，超长文本会把 flag 列冲散。
func opTitle(node map[string]any) string {
	s := firstLine(str(node["summary"]))
	if s == "" {
		s = firstLine(str(node["description"]))
	}
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func truthy(v any) bool { b, _ := v.(bool); return b }

// firstString 取首个字符串（Swagger 的 consumes 可能是单个串或数组）。
func firstString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				return s
			}
		}
	}
	return ""
}

// firstContentType 取 content 段的第一个 content-type（排序后取首个，保证确定性）。
func firstContentType(v any) string {
	m, _ := v.(map[string]any)
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// JSON 优先（同一 operation 允许同时声明 json 与 xml，默认发 json 更符合预期）
	for _, k := range keys {
		if strings.Contains(k, "json") {
			return k
		}
	}
	return keys[0]
}

// firstContentSchema 取 content 段第一个 schema。
func firstContentSchema(v map[string]any) map[string]any {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !strings.Contains(k, "json") {
			continue
		}
		if node, ok := v[k].(map[string]any); ok {
			if s, ok := node["schema"].(map[string]any); ok {
				return s
			}
		}
	}
	for _, k := range keys {
		if node, ok := v[k].(map[string]any); ok {
			if s, ok := node["schema"].(map[string]any); ok {
				return s
			}
		}
	}
	return map[string]any{}
}

// deriveLeaf 在没有 operationId 时造一个确定的命令名：GET /pet/{petId} → get_pet_by_pet_id。
//
// 这是**命名**，不是语义推断；同一份 spec 任何时候都得到同一个名字。
func deriveLeaf(method, path string) string {
	parts := []string{strings.ToLower(method)}
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			parts = append(parts, "by", snake(strings.Trim(seg, "{}")))
			continue
		}
		parts = append(parts, snake(seg))
	}
	return strings.Join(parts, "_")
}

// sanitizeLeaf 把任意 operationId 收敛到能力名允许的字符集（`[a-z0-9_-]`，全小写）。
//
// 为什么必须收敛而不是删字符：能力名是**声明键**，它既要能被 registry.validCapability
// 接受（ADR-013 的字符集），又要与命令名一一对应（命令面把 `_` 换成 `-`）。两种常见写法
// `pet.getById` / `pet-get-by-id` 收敛后是同一个 `pet_get_by_id`——如果删点删横线，
// 它们会撞成 `petgetbyid`，两个 operation 就只能活一个。
func sanitizeLeaf(s string) string {
	out := snake(s)
	if out == "" {
		return "op"
	}
	return out
}

// snake 把 camelCase / kebab-case / 空格 统一成 snake_case（CLI 键的唯一形态）。
func snake(s string) string {
	var b strings.Builder
	prevLower := false
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			if prevLower {
				b.WriteRune('_')
			}
			b.WriteRune(r + ('a' - 'A'))
			prevLower = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevLower = r >= 'a' && r <= 'z'
		default:
			b.WriteRune('_')
			prevLower = false
		}
	}
	out := b.String()
	for strings.Contains(out, "__") {
		out = strings.ReplaceAll(out, "__", "_")
	}
	return strings.Trim(out, "_")
}
