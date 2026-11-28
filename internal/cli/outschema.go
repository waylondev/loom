package cli

import (
	"reflect"
	"strings"
	"time"

	"github.com/loom-cli/loom-sdk/types"
)

// 本文件是「能力出参」的唯一事实来源。
//
// 为什么需要它：信封的 result 由**命令面**产生，而 loom schema 要对 agent 声明它长什么样。
// 如果 schema 手写一份 map、命令面再手写一份 map，同一件事就有两个来源，漂移只是时间问题
// （M1 就漂了：schema 说 file.write -> {ok}，实际返回 {affected}；说 file.delete -> {ok}，
// 实际返回 {deleted}）。
//
// 现在的约束：**能力 → SDK 返回类型**只在这里映射一次，schema 由该类型反射推导，
// 命令面也直接返回同一个类型。三处（契约/schema/实现）物理上共用一份定义，无法再漂。

// capabilityResultType 是能力名 → 信封 result 的类型。新增能力只需在这里加一行。
//
// 找不到 → nil：schema 省略 output（仍是合法 draft-07），命令面也不该存在该能力。
func capabilityResultType(name string) reflect.Type {
	switch name {
	case "db.query":
		return reflect.TypeOf(types.QueryResult{})
	case "db.write":
		return reflect.TypeOf(types.WriteResult{})
	case "db.schema":
		return reflect.TypeOf(types.SchemaResult{})
	case "mq.consume":
		return reflect.TypeOf(types.ConsumeResult{})
	case "mq.publish":
		return reflect.TypeOf(types.PublishResult{})
	case "file.list":
		return reflect.TypeOf(types.ListResult{})
	case "file.open":
		return reflect.TypeOf(types.ReadResult{})
	case "file.write":
		return reflect.TypeOf(types.WriteResult{})
	case "file.delete":
		return reflect.TypeOf(types.DeleteResult{})
	case "echo.echo":
		return reflect.TypeOf(types.EchoResp{})
	}
	return nil
}

// outputSchema 合成能力返回结构的 draft-07（03 §4.2：对应信封 result）。
func outputSchema(name string) map[string]any {
	t := capabilityResultType(name)
	if t == nil {
		return nil
	}
	return schemaOfType(t, 0)
}

// maxSchemaDepth 防自引用类型无限递归（正常出参最多三层）。
const maxSchemaDepth = 8

// timeType 用于把 time.Time 识别为 RFC3339 字符串（信封里就是 string）。
var timeType = reflect.TypeOf(time.Time{})

// schemaOfType 把 Go 类型转成 draft-07 片段。
//
// 映射规则（与 encoding/json 的实际行为一致，不发明）：
//   - struct  → object，属性名取 json tag，`required` = 没有 omitempty 的字段
//   - slice   → array + items
//   - []byte  → string + contentEncoding:base64（Go 的 JSON 编码结果，见 03 §2.3）
//   - map     → object（额外属性任意）
//   - any     → {}（任意类型，如 db.query 的 rows 单元格）
//   - 数值    → integer / number；bool → boolean；string → string
func schemaOfType(t reflect.Type, depth int) map[string]any {
	if t == nil || depth > maxSchemaDepth {
		return map[string]any{}
	}
	// 指针按被指类型处理（出参里指针只用于可空）
	if t.Kind() == reflect.Ptr {
		return schemaOfType(t.Elem(), depth+1)
	}
	if t == timeType {
		return map[string]any{"type": "string", "format": "date-time"}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		// []byte 是"字节串"，JSON 里是 base64 字符串，不是数组
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{
			"type":  "array",
			"items": schemaOfType(t.Elem(), depth+1),
		}
	case reflect.Map:
		return map[string]any{
			"type":                 "object",
			"additionalProperties": schemaOfType(t.Elem(), depth+1),
		}
	case reflect.Interface:
		return map[string]any{} // any：形状由数据决定
	case reflect.Struct:
		return structSchema(t, depth)
	}
	return map[string]any{}
}

// structSchema 生成 object 片段：json tag 为属性名，`json:"-"` 跳过，
// 无 omitempty 的字段进 `required`（它们在任何成功信封里必然出现）。
func structSchema(t reflect.Type, depth int) map[string]any {
	props := map[string]any{}
	required := []string{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // 未导出：不参与 JSON
			continue
		}
		name, opts := jsonTag(f)
		if name == "" {
			continue
		}
		props[name] = schemaOfType(f.Type, depth+1)
		if !opts.omitempty {
			required = append(required, name)
		}
	}
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// tagOpts 是 json tag 里对本文件有意义的选项。
type tagOpts struct{ omitempty bool }

// jsonTag 解析字段的 json tag。未标注时按 Go 字段名（encoding/json 的默认行为）。
func jsonTag(f reflect.StructField) (string, tagOpts) {
	tag, ok := f.Tag.Lookup("json")
	if !ok {
		return f.Name, tagOpts{}
	}
	parts := strings.Split(tag, ",")
	name := parts[0]
	var o tagOpts
	for _, p := range parts[1:] {
		if p == "omitempty" {
			o.omitempty = true
		}
	}
	if name == "-" {
		return "", o
	}
	if name == "" {
		name = f.Name
	}
	return name, o
}
