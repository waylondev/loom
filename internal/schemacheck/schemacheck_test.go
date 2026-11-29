package schemacheck

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestCheckClean 断言一致的 result 不产生任何 warning（对账不能误报）。
func TestCheckClean(t *testing.T) {
	sch := json.RawMessage(`{
		"type": "object",
		"required": ["columns", "rows", "row_count"],
		"properties": {
			"columns":   {"type": "array"},
			"rows":      {"type": "array"},
			"row_count": {"type": "integer"}
		}
	}`)
	res := map[string]any{
		"columns":   []any{"a"},
		"rows":      []any{[]any{"1"}},
		"row_count": int64(1),
	}
	if ws := Check(sch, res); len(ws) != 0 {
		t.Fatalf("一致的 result 不应告警: %v", ws)
	}
}

// TestCheckMissingRequired 断言 required 键缺失被报出。
func TestCheckMissingRequired(t *testing.T) {
	sch := json.RawMessage(`{"type":"object","required":["a","b"],"properties":{"a":{"type":"string"},"b":{"type":"integer"}}}`)
	ws := Check(sch, map[string]any{"a": "x"})
	if len(ws) != 1 || !strings.Contains(ws[0], `"b"`) {
		t.Fatalf("want 缺 b 一条, got %v", ws)
	}
}

// TestCheckUndeclaredKey 断言未声明键被报出（limit 类漂移的典型征兆）。
func TestCheckUndeclaredKey(t *testing.T) {
	sch := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)
	ws := Check(sch, map[string]any{"ok": true, "limit": 100})
	if len(ws) != 1 || !strings.Contains(ws[0], `"limit"`) {
		t.Fatalf("want 未声明键 limit, got %v", ws)
	}
	// 显式 additionalProperties:true 时不再报。
	sch2 := json.RawMessage(`{"type":"object","additionalProperties":true,"properties":{"ok":{"type":"boolean"}}}`)
	if ws := Check(sch2, map[string]any{"ok": true, "limit": 100}); len(ws) != 0 {
		t.Fatalf("additionalProperties:true 不应告警: %v", ws)
	}
}

// TestCheckTypeMismatch 断言共有键的顶层类型不符被报出。
func TestCheckTypeMismatch(t *testing.T) {
	sch := json.RawMessage(`{"type":"object","properties":{"row_count":{"type":"integer"},"meta":{"type":"object"}}}`)
	ws := Check(sch, map[string]any{"row_count": "1", "meta": []any{}})
	if len(ws) != 2 {
		t.Fatalf("want 两条类型不符, got %v", ws)
	}
}

// TestCheckTopLevelNotObject 断言顶层形状不符被报出。
func TestCheckTopLevelNotObject(t *testing.T) {
	sch := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	ws := Check(sch, []any{"a"})
	if len(ws) != 1 || !strings.Contains(ws[0], "object") {
		t.Fatalf("want 顶层 object 不符, got %v", ws)
	}
}

// TestCheckGoNativeTypes 断言 gob 解码出的 Go 原生类型（[]string、map[string]string）
// 不会被误判成形状不符——这是首个真机调用抓到的误报。
func TestCheckGoNativeTypes(t *testing.T) {
	sch := json.RawMessage(`{
		"type": "object",
		"required": ["columns", "rows", "row_count"],
		"properties": {
			"columns":   {"type": "array", "items": {"type": "string"}},
			"rows":      {"type": "array"},
			"row_count": {"type": "integer"}
		}
	}`)
	res := map[string]any{
		"columns":   []string{"a"}, // Go 原生 slice，不是 []any
		"rows":      [][]int{{1}},
		"row_count": int64(1),
	}
	if ws := Check(sch, res); len(ws) != 0 {
		t.Fatalf("Go 原生类型不应误报: %v", ws)
	}
	// 也接受 map[string]string 形式的对象。
	sch2 := json.RawMessage(`{"type":"object","properties":{"meta":{"type":"object"}}}`)
	if ws := Check(sch2, map[string]string{"meta": "x"}); len(ws) != 1 {
		t.Fatalf("want meta 不是 object 一条, got %v", ws)
	}
	if ws := Check(sch2, map[string]any{"meta": map[string]string{"k": "v"}}); len(ws) != 0 {
		t.Fatalf("map[string]string 应被视为 object: %v", ws)
	}
}

// TestCheckNullIsOmitted 断言 null 视为「可选字段未提供」，不算形状漂移。
// 否则每个可选参数都会在每次调用里制造噪音（ADR-045 真机发现的）。
func TestCheckNullIsOmitted(t *testing.T) {
	sch := json.RawMessage(`{
		"type": "object",
		"properties": {
			"mode":  {"type": "string"},
			"tags":  {"type": "array"},
			"meta":  {"type": "object"},
			"nul":   {"type": "null"}
		}
	}`)
	if ws := Check(sch, map[string]any{"mode": nil, "tags": nil, "meta": nil, "nul": nil}); len(ws) != 0 {
		t.Fatalf("null 不该报: %v", ws)
	}
	// 非 null 的错类型仍要报（不能因为放宽 null 而漏判）。
	if ws := Check(sch, map[string]any{"mode": 1}); len(ws) != 1 {
		t.Fatalf("integer 冒充 string 应报一条: %v", ws)
	}
	// required 的键给了 null：存在性满足，不算缺失（null ≠ 缺失的判定交插件语义）。
	sch2 := json.RawMessage(`{"type":"object","required":["k"],"properties":{"k":{"type":"string"}}}`)
	if ws := Check(sch2, map[string]any{"k": nil}); len(ws) != 0 {
		t.Fatalf("required 键为 null 不该报缺失: %v", ws)
	}
	if ws := Check(sch2, map[string]any{}); len(ws) != 1 {
		t.Fatalf("required 键缺失必须报一条: %v", ws)
	}
}

// TestCheckNoSchemaOrNoProps 断言未声明不动约束（不虚构）。
func TestCheckNoSchemaOrNoProps(t *testing.T) {
	if ws := Check(nil, map[string]any{"anything": 1}); len(ws) != 0 {
		t.Fatalf("无 schema 不应告警: %v", ws)
	}
	if ws := Check(json.RawMessage(`{"type":"object","properties":{}}`), map[string]any{"x": 1}); len(ws) != 0 {
		t.Fatalf("properties 为空不应告警: %v", ws)
	}
}

// TestCheckBadSchema 断言 schema 本身非法时报一条可读诊断（不 panic）。
func TestCheckBadSchema(t *testing.T) {
	ws := Check(json.RawMessage(`{not json`), map[string]any{})
	if len(ws) != 1 || !strings.Contains(ws[0], "output_schemas") {
		t.Fatalf("want 非法 schema 诊断, got %v", ws)
	}
}
