package types

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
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
	canon, cerr := Canonical(raw)
	if cerr != nil {
		t.Fatalf("Canonical 报错: %v", cerr)
	}
	src := InvokeResult{Result: canon}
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
	cv, cerr := Canonical(in)
	if cerr != nil {
		t.Fatalf("Canonical 报错: %v", cerr)
	}
	got := cv.(map[string]any)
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
		got2, err2 := Canonical(v)
		if err2 != nil || got2 != v {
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

// TestCanonicalRejectsUnknownStruct 未登记的结构体必须在**编码前**被判死：
// 否则 gob 在编码端才失败，宿主只看到 `reading body unexpected EOF`，
// 结果与原因一起丢（09 §8.19 / §8.29 两次真机事故的同一根因）。
func TestCanonicalRejectsUnknownStruct(t *testing.T) {
	type myDoc struct{ A int }
	_, err := Canonical(map[string]any{"doc": myDoc{A: 1}})
	if err == nil {
		t.Fatal("未登记结构体应报错")
	}
	if !strings.Contains(err.Error(), "myDoc") || !strings.Contains(err.Error(), "$.doc") {
		t.Fatalf("错误应点名类型与路径，实际 %v", err)
	}

	// 已登记的载体（OrderedObject）必须能过，且保持顺序
	o := OrderedObject{Fields: []Field{{Key: "z", Value: 1}, {Key: "a", Value: 2}}}
	got, err := Canonical(map[string]any{"o": o})
	if err != nil {
		t.Fatalf("OrderedObject 应允许上 wire: %v", err)
	}
	b, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(b), `{"z":1,"a":2}`) {
		t.Fatalf("OrderedObject 顺序丢失: %s / %v", b, err)
	}
}

// TestWireErrorJSONRoundTrip ADR-101：错误也走类型化通道。
// 用例刻意选带冒号的目标系统报错——旧的前缀解析会把 `dial tcp 127.0.0.1`
// 当成 code，静默退化成 GENERIC（这正是要消灭的"文本契约"脆性）。
func TestWireErrorJSONRoundTrip(t *testing.T) {
	orig := &PluginError{Code: ErrConnectFailed, Message: `dial tcp 127.0.0.1:5432: connect: refused`}
	wire := Wire(orig)
	if !strings.HasPrefix(wire.Error(), "{") {
		t.Fatalf("线协议应是 JSON，实际 %q", wire.Error())
	}
	got := DecodeWireError(wire)
	pe, ok := got.(*PluginError)
	if !ok {
		t.Fatalf("解码应得 *PluginError，实际 %T", got)
	}
	if pe.Code != ErrConnectFailed {
		t.Fatalf("code 丢了：%q（原始 message %q）", pe.Code, pe.Message)
	}
	if pe.Message != orig.Message {
		t.Fatalf("message 应逐字保留：%q", pe.Message)
	}

	// 目标系统自己返回的 JSON 报错原文，不得被当成信封吃掉
	raw := DecodeWireError(errors.New(`{"error":"invalid jql"}`)).(*PluginError)
	if raw.Code != ErrGeneric || raw.Message != `{"error":"invalid jql"}` {
		t.Fatalf("非信封 JSON 应原样保留，实际 %#v", raw)
	}
}

// TestWireErrorKeepsPartial（ADR-105）：partial 必须跑完"插件进程 → 宿主"这一趟线协议。
// 旧 DecodeWireError 用 &PluginError{Code, Message} 重建对象，会把 partial 丢掉，
// 于是信封里永远是 null——这类丢字段只有跨进程测才抓得到。
func TestWireErrorKeepsPartial(t *testing.T) {
	orig := EPartial(ErrGeneric, "constraint failed: UNIQUE constraint failed: t.id (1555)",
		map[string]any{"applied": 1, "unit": "rows", "rolled_back": false})
	wire := Wire(orig)
	if !strings.Contains(wire.Error(), `"partial"`) {
		t.Fatalf("线协议里没有 partial：%s", wire.Error())
	}
	pe := DecodeWireError(wire).(*PluginError)
	if pe.Code != ErrGeneric || !strings.Contains(pe.Message, "UNIQUE constraint failed") {
		t.Fatalf("code/message 丢了：%#v", pe)
	}
	if got := pe.Partial["applied"]; got != float64(1) && got != 1 {
		t.Fatalf("partial.applied 丢了：%#v", pe.Partial)
	}
	if pe.Partial["unit"] != "rows" || pe.Partial["rolled_back"] != false {
		t.Fatalf("partial 形状变了：%#v", pe.Partial)
	}

	// 没有 partial 的错误仍是干净的 nil（信封里 omitempty 不产生空对象）。
	if plain := DecodeWireError(Wire(&PluginError{Code: ErrTimeout, Message: "deadline exceeded"})).(*PluginError); plain.Partial != nil {
		t.Fatalf("无 partial 的错误不应凭空长出 partial：%#v", plain.Partial)
	}
}
