// TestBindArgs 钉住 ADR-082 的绑定口径：标量类型化、整数不丢精度、嵌套拒收、
// 尾部多余内容拒收。每条失败都要求是 BAD_ARGUMENT——绑定错误是调用方契约错误，
// 不能被说成 GENERIC（否则 agent 会以为目标系统坏了）。
package types

import (
	"strings"
	"testing"
)

func TestBindArgs(t *testing.T) {
	ok := []struct {
		name string
		in   any
		want []any
	}{
		{"nil", nil, nil},
		{"空串", "", nil},
		{"空白", "   ", nil},
		{"空数组", "[]", []any{}},
		{"四类标量", `[1,"a",null,true]`, []any{int64(1), "a", nil, true}},
		{"小数", `[1.5]`, []any{1.5}},
		{"int64 上限不丢精度", `[9223372036854775807]`, []any{int64(9223372036854775807)}},
		{"超出 int64 退 float64", `[9223372036854775808]`, []any{float64(9223372036854775808)}},
		{"带引号与换行原样", `["it's\nline"]`, []any{"it's\nline"}},
	}
	for _, c := range ok {
		got, err := BindArgs(c.in)
		if err != nil {
			t.Fatalf("%s: 意外错误 %v", c.name, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: 元素数 %d，期望 %d", c.name, len(got), len(c.want))
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: [%d] = %#v，期望 %#v", c.name, i, got[i], c.want[i])
			}
		}
	}

	bad := []struct {
		name string
		in   any
		want string
	}{
		{"非字符串入参", []any{1}, "必须是 JSON 数组文本"},
		{"不是数组", `{"a":1}`, "不是合法 JSON 数组"},
		{"语法坏", `[1,`, "不是合法 JSON 数组"},
		{"尾部多余", `[1] x`, "多余内容"},
		{"嵌套数组", `[[1]]`, "嵌套数组"},
		{"嵌套对象", `[{"a":1}]`, "嵌套对象"},
	}
	for _, c := range bad {
		_, err := BindArgs(c.in)
		if err == nil {
			t.Fatalf("%s: 期望报错", c.name)
		}
		pe := FromError(err)
		if pe.Code != ErrBadArgument {
			t.Fatalf("%s: 错误码 %s，期望 %s", c.name, pe.Code, ErrBadArgument)
		}
		if !strings.Contains(pe.Message, c.want) {
			t.Fatalf("%s: 文案 %q 不含 %q", c.name, pe.Message, c.want)
		}
		// 元素级错的 message 必须以 `--params ` 开头（ADR-123）：这些错来自插件侧、
		// 宿主不会再包一层，没有前缀的话 agent 只看到 "params[0] …" 认不出是哪个 flag。
		if !strings.HasPrefix(pe.Message, "--params ") {
			t.Fatalf("%s: 文案 %q 缺 --params 前缀", c.name, pe.Message)
		}
	}
}

// TestBindArgsBinary 钉住 ADR-084 的二进制入参：{"$b64":"..."} → []byte，
// 且这个形态不能被泛化成一个"随便传对象"的口子。
func TestBindArgsBinary(t *testing.T) {
	got, err := BindArgs(`[{"$b64":"AP+A/g=="}]`)
	if err != nil {
		t.Fatalf("二进制入参: 意外错误 %v", err)
	}
	b, ok := got[0].([]byte)
	if !ok {
		t.Fatalf("二进制入参: 期望 []byte，得到 %T", got[0])
	}
	if len(b) != 4 || b[0] != 0x00 || b[1] != 0xFF || b[2] != 0x80 || b[3] != 0xFE {
		t.Fatalf("二进制入参: 字节 %v，期望 00 ff 80 fe", b)
	}

	for _, c := range []struct{ name, in, want string }{
		{"非法 base64", `[{"$b64":"不是base64"}]`, "不是合法 base64"},
		{"$b64 值不是字符串", `[{"$b64":1}]`, "嵌套对象"},
		{"多带一个键", `[{"$b64":"AP+A/g==","x":1}]`, "嵌套对象"},
		{"键名不认识", `[{"$bin":"AP+A/g=="}]`, "嵌套对象"},
	} {
		_, err := BindArgs(c.in)
		if err == nil {
			t.Fatalf("%s: 期望报错", c.name)
		}
		if pe := FromError(err); pe.Code != ErrBadArgument || !strings.Contains(pe.Message, c.want) {
			t.Fatalf("%s: 得到 %s / %q，期望 %s 且含 %q", c.name, pe.Code, pe.Message, ErrBadArgument, c.want)
		}
	}
}
