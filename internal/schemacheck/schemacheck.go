// Package schemacheck 对账「插件自述的出参 schema」与「真实返回的 result」。
//
// 为什么需要（docs/10 §3.3）：ADR-041 之后出参契约完全由 manifest 的
// output_schemas 声明，宿主不再从 SDK 类型推导。声明与实现是两份事实，
// 一旦漂移（典型如早已删除的 `limit` 仍被声明），agent 会照着不存在的东西解析。
// 离线无法为每个驱动都造真实后端，所以这里做**运行期对账**：每次成功调用都把
// 真实 result 与声明比一遍，不一致只进 `warnings`（不改 exit_code、不拦截结果）——
// 对账是诊断信号，不是门禁：真实结果才是权威，声明错了要修声明。
//
// 只做轻量检查（顶层类型、required 键、未声明键），不追求完整 draft-07：
// 完整校验器属于第三方库能力（§4 Library-First），这里补的是缺口而非取代它。
package schemacheck

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Check 返回 result 与 schema 的差异描述（空切片表示一致）。
//
// 规则（只报能确定的事实，不做猜测）：
//  1. schema 声明 `type:object` 而 result 不是对象 → 报。
//  2. `required` 中的键在 result 里缺失 → 报。
//  3. result 出现 `properties` 未声明的键 → 报（除非 schema 显式 `additionalProperties:true`）。
//  4. 两边都声明了的键，顶层类型不符 → 报（`null` 视为未提供，不算不符）。
//
// 声明里 `properties` 为空视为「未声明形状」，跳过 3、4（不虚构约束）。
func Check(schema json.RawMessage, result any) []string {
	if len(schema) == 0 {
		return nil
	}
	var sch map[string]any
	if err := json.Unmarshal(schema, &sch); err != nil {
		return []string{"output_schemas 不是合法 JSON: " + err.Error()}
	}

	typ, _ := sch["type"].(string)
	if typ == "object" {
		obj, ok := asObject(result)
		if !ok {
			return []string{fmt.Sprintf("result 类型是 %s，output_schemas 声明为 object", jsonTypeOf(result))}
		}
		return checkObject(sch, obj)
	}
	// 非 object 顶层：只核对类型。
	if typ != "" && !typeMatches(typ, result) {
		return []string{fmt.Sprintf("result 类型是 %s，output_schemas 声明为 %s", jsonTypeOf(result), typ)}
	}
	return nil
}

func checkObject(sch, obj map[string]any) []string {
	var out []string

	// 2. required 键必须存在。
	if req, ok := sch["required"].([]any); ok {
		for _, r := range req {
			k, _ := r.(string)
			if k == "" {
				continue
			}
			if _, has := obj[k]; !has {
				out = append(out, fmt.Sprintf("result 缺少 required 键 %q", k))
			}
		}
	}

	props, hasProps := sch["properties"].(map[string]any)
	if !hasProps || len(props) == 0 {
		return out // 未声明形状：不虚构约束
	}

	// 3. 未声明键（除非显式 additionalProperties:true）。
	allowExtra, _ := sch["additionalProperties"].(bool)
	if !allowExtra {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, declared := props[k]; !declared {
				out = append(out, fmt.Sprintf("result 出现未声明键 %q", k))
			}
		}
	}

	// 4. 共有键的顶层类型。
	for k, p := range props {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		want, _ := pm["type"].(string)
		if want == "" {
			continue
		}
		v, has := obj[k]
		if !has {
			continue // 缺键由 required 负责报，非 required 的缺键是合法省略
		}
		// null 视为「该可选字段未提供」（JSON 里缺值与 null 常等价），不算形状漂移——
		// 否则每个可选参数都会在每次调用里制造一条噪音 warning。schema 显式声明
		// type:null 时才把 null 当值比对。
		if v == nil && want != "null" {
			continue
		}
		if !typeMatches(want, v) {
			out = append(out, fmt.Sprintf("result.%s 类型是 %s，output_schemas 声明为 %s", k, jsonTypeOf(v), want))
		}
	}
	return out
}

// typeMatches 判断 JSON 值是否符合 draft-07 基础类型名。
// 用反射而不是类型断言：插件返回值经 gob 解码可能是 `[]string`、`map[string]string`
// 等 Go 原生类型（不是 `[]any`/`map[string]any`），类型断言会误报。
func typeMatches(want string, v any) bool {
	switch want {
	case "object":
		k := kindOf(v)
		return k == reflect.Map || k == reflect.Struct
	case "array":
		k := kindOf(v)
		return k == reflect.Slice || k == reflect.Array
	case "string":
		return kindOf(v) == reflect.String
	case "boolean":
		return kindOf(v) == reflect.Bool
	case "integer":
		k := kindOf(v)
		switch k {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return true
		case reflect.Float32, reflect.Float64:
			f := reflect.ValueOf(v).Float()
			return f == float64(int64(f))
		}
		return false
	case "number":
		k := kindOf(v)
		switch k {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
			return true
		}
		return false
	case "null":
		return v == nil
	}
	return true // 未识别的类型名不判断
}

func kindOf(v any) reflect.Kind {
	if v == nil {
		return reflect.Invalid
	}
	return reflect.ValueOf(v).Kind()
}

// asObject 把「JSON 对象」值取成 map[string]any（兼容 map[string]any / map[string]string 等）。
func asObject(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	out := make(map[string]any, rv.Len())
	for _, k := range rv.MapKeys() {
		out[k.String()] = rv.MapIndex(k).Interface()
	}
	return out, true
}

// jsonTypeOf 给出 JSON 友好类型名（用于差异描述）。
func jsonTypeOf(v any) string {
	switch kindOf(v) {
	case reflect.Invalid:
		return "null"
	case reflect.Map, reflect.Struct:
		return "object"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	default:
		return strings.TrimPrefix(fmt.Sprintf("%T", v), "types.")
	}
}
