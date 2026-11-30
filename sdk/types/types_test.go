package types

import (
	"bytes"
	"encoding/gob"
	"errors"
	"strings"
	"testing"
)

// TestDecodeWireError ADR-017：net/rpc 只传错误文本，宿主必须能把它还原为
// 结构化 code（否则插件侧 code 全部退化为 GENERIC，03 §3 / 08 §4 映射失效）。
func TestDecodeWireError(t *testing.T) {
	cases := []struct {
		in   error
		code ErrorCode
		msg  string
	}{
		{errors.New("CONNECT_FAILED: dial tcp: refused"), ErrConnectFailed, "dial tcp: refused"},
		{errors.New("SERVICE_NOT_AVAILABLE: db.write not implemented"), ErrServiceNotAvailable, "db.write not implemented"},
		{errors.New("PATH_VIOLATION: escaping root"), ErrPathViolation, "escaping root"},
		{errors.New("BAD_ARGUMENT: --sql required"), ErrBadArgument, "--sql required"},
		// 未知前缀 → GENERIC（不猜）
		{errors.New("plugin x: handshake failed"), ErrGeneric, "plugin x: handshake failed"},
		{errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), ErrGeneric, "dial tcp 127.0.0.1:1: connect: connection refused"},
	}
	for _, c := range cases {
		got := DecodeWireError(c.in)
		pe, ok := got.(*PluginError)
		if !ok {
			t.Errorf("%q: got %T, want *PluginError", c.in, got)
			continue
		}
		if pe.Code != c.code {
			t.Errorf("%q: code=%s want %s", c.in, pe.Code, c.code)
		}
		if pe.Message != c.msg {
			t.Errorf("%q: msg=%q want %q", c.in, pe.Message, c.msg)
		}
	}
}

// TestDecodeWireErrorPassthrough 已是 *PluginError 时不重复解包。
func TestDecodeWireErrorPassthrough(t *testing.T) {
	orig := E(ErrTimeout, "slow")
	got := DecodeWireError(orig)
	if got != error(orig) {
		t.Errorf("must return the same pointer")
	}
	if DecodeWireError(nil) != nil {
		t.Error("nil → nil")
	}
}

// TestPluginErrorWireFormat wire 文本格式 = `<CODE>: <message>`（编码/解码同源）。
func TestPluginErrorWireFormat(t *testing.T) {
	if got := E(ErrBadArgument, "bad").Error(); got != "BAD_ARGUMENT: bad" {
		t.Errorf("wire format=%q", got)
	}
	if got := (&PluginError{Code: ErrTimeout}).Error(); got != "TIMEOUT: " {
		t.Errorf("no-message format=%q (分隔符必须保留，否则宿主无法识别裸 code)", got)
	}
}

// TestIsKnownCode 只有稳定清单内的 code 才被信任。
func TestIsKnownCode(t *testing.T) {
	if !IsKnownCode(ErrServiceNotAvailable) {
		t.Error("SERVICE_NOT_AVAILABLE must be known")
	}
	if IsKnownCode("NOT_A_CODE") {
		t.Error("unknown code must not be trusted")
	}
}

// TestCanonicalMakesAnyJSONValueWireSafe 盯住 CI e2e 暴露的真 bug：
// gob 对 interface 里的具体类型要求注册，插件返回 [][]any（db.query 的 rows
// 天然是二维数组）时编码端直接失败，宿主只看到 `reading body unexpected EOF`，
// 合法的 JSON 结果被判成 GENERIC。Canonical 必须把任意 JSON 值规整成
// map[string]any / []any 再上 wire。
func TestCanonicalMakesAnyJSONValueWireSafe(t *testing.T) {
	// 未规整：gob 必然失败（这条断言就是失败症状本身，防止有人"顺手"删掉 Canonical）
	raw := map[string]any{
		"columns": []string{"value"},
		"rows":    [][]any{{"hello"}},
	}
	if err := gob.NewEncoder(&bytes.Buffer{}).Encode(&InvokeResult{Result: raw}); err == nil {
		t.Fatal("未规整的 [][]any 竟然能编码：本用例的前提变了，请复查 Canonical 的必要性")
	} else if !strings.Contains(err.Error(), "type not registered") {
		t.Fatalf("期望 gob 注册类错误，实际 %v", err)
	}

	// 规整后：round-trip 还原成 JSON 数组形状（[]any 的 []any）
	src := InvokeResult{Result: Canonical(raw)}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&src); err != nil {
		t.Fatalf("规整后仍无法编码: %v", err)
	}
	var out InvokeResult
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	m := out.Result.(map[string]any)
	rows, ok := m["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("rows 形状=%#v", m["rows"])
	}
	row, ok := rows[0].([]any)
	if !ok || len(row) != 1 || row[0] != "hello" {
		t.Fatalf("row 形状=%#v", rows[0])
	}
}

// TestCanonicalShapes 规整只重排容器，不动标量与 []byte：
// 改数值类型会推翻宿主/插件既有断言（int64 vs int），[]byte 必须保持字节
// （信封侧再转 base64），不能被摊成 []any 的数字数组。
func TestCanonicalShapes(t *testing.T) {
	nilSlice := []any(nil)
	var nilMap map[string]string
	in := map[string]any{
		"n":     int(7),
		"big":   int64(8),
		"f":     float64(1.5),
		"ok":    true,
		"nil_s": nilSlice,
		"nil_m": nilMap,
		"bytes": []byte("hi"),
		"nested": []any{
			map[string]string{"k": "v"},
			[][]int{{1, 2}},
		},
	}
	got := Canonical(in).(map[string]any)
	if got["n"] != int(7) || got["big"] != int64(8) || got["f"] != float64(1.5) || got["ok"] != true {
		t.Errorf("标量被改动了: %#v", got)
	}
	if got["nil_s"] != nil || got["nil_m"] != nil {
		t.Errorf("nil 容器应保持 nil（JSON null），实际 %#v / %#v", got["nil_s"], got["nil_m"])
	}
	if b, ok := got["bytes"].([]byte); !ok || string(b) != "hi" {
		t.Errorf("[]byte 应原样保留，实际 %#v", got["bytes"])
	}
	nested := got["nested"].([]any)
	if m, ok := nested[0].(map[string]any); !ok || m["k"] != "v" {
		t.Errorf("嵌套 map 应规整为 map[string]any，实际 %#v", nested[0])
	}
	inner := nested[1].([]any)
	if len(inner) != 1 || len(inner[0].([]any)) != 2 {
		t.Errorf("嵌套 [][]int 应规整为 [][]any，实际 %#v", nested[1])
	}
	// 非容器入参不 panic
	for _, v := range []any{nil, "x", 1, 1.5, true} {
		if Canonical(v) != v {
			t.Errorf("%#v 应原样返回", v)
		}
	}
}

// TestNormalizeJSONEmptySlices gob 把零长切片还原成 nil，对 agent 就是 JSON null；
// NormalizeJSON 必须在解码点把它变回空数组（03 §2.3 字段集恒定）。
//
// 元驱动（ADR-041）下，能力结果以 map[string]any / []any 承载，本测试用
// InvokeResult 验证空切片归一。
func TestNormalizeJSONEmptySlices(t *testing.T) {
	// 0 行结果集：rows 是空 []any（gob 后可能变 nil）
	src := InvokeResult{Result: map[string]any{
		"columns": []any{"body"},
		"rows":    []any{},
	}}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&src); err != nil {
		t.Fatal(err)
	}
	var out InvokeResult
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatal(err)
	}
	m := out.Result.(map[string]any)
	if m["rows"] != nil {
		t.Skip("gob 保留了空切片，本环境无需规整")
	}
	NormalizeJSON(&out)
	m = out.Result.(map[string]any)
	rows := m["rows"].([]any)
	if rows == nil || len(rows) != 0 {
		t.Errorf("rows must be empty slice, got %#v", m["rows"])
	}
	if cols := m["columns"].([]any); len(cols) != 1 {
		t.Errorf("columns must be preserved, got %#v", m["columns"])
	}
	// 非结构体/非指针入参不得 panic
	NormalizeJSON(nil)
	NormalizeJSON("x")
	var s string
	NormalizeJSON(&s)
}
