// 二进制列的判定与编码：一份事实，四个 SQL 驱动共用。
//
// 为什么这件事在 SDK 而不是各驱动里各写一份：它回答的不是"这个方言有哪些类型"
// （那是驱动的事），而是**"JSON 里怎么表达字节"这条协议**——值是数据，JSON 没有
// 字节类型，唯一无损表达是 base64。四个驱动若各写一张类型名表，必然漂移
// （同一个 BLOB 在 sqlite 叫 BLOB、在 PG 叫 bytea、在 Oracle 叫 RAW），
// 而 agent 侧要面对的是同一条规则：**二进制值一律是 `{"$b64":"..."}`，与入参同构**。
package types

import (
	"encoding/base64"
	"strings"
	"unicode"
	"unicode/utf8"
)

// binaryTypeNames 是"字节容器"的类型名（服务端/驱动自述名，比较前统一大写去参数）。
//
// 只收**存任意字节**的类型，不收 GEOMETRY/JSON 这类"虽然底层是二进制、但有自己文本
// 表达"的类型——它们的文本表达由数据库自己定义，插件替它 base64 反而是丢信息。
var binaryTypeNames = map[string]bool{
	"BLOB":       true,
	"TINYBLOB":   true,
	"MEDIUMBLOB": true,
	"LONGBLOB":   true,
	"BYTEA":      true,
	"BINARY":     true,
	"VARBINARY":  true,
	"RAW":        true,
	"LONGRAW":    true,
	"IMAGE":      true,
	"BYTES":      true,
}

// IsBinaryColumnType 判断驱动自述的列类型名是不是二进制类型（ADR-084）。
//
// 入参就是 column_types 里那个字符串（如 "BLOB" / "bytea" / "RAW(16)"）。
// 判定方式是**整名比对**（大写、去空白、去掉 "(n)"/"(n,m)" 参数），不做子串匹配：
// 子串匹配会让 "LONGBLOB" 之外的东西（例如带类型修饰的表达式名）误命中，
// 把普通文本当字节 base64 出去——那是在替数据库改主意。
// 空串（驱动没说）不是二进制：插件不拿它猜类型，改为"值自己说不清就按字节出"
// （见 IsBinaryValue 的调用点）。
func IsBinaryColumnType(name string) bool {
	return binaryTypeNames[normalizeTypeName(name)]
}

// IsBinaryValue 决定一列的值要不要按二进制出：类型名说是二进制，或者**类型名缺失且
// 字节根本不是合法 UTF-8**（ADR-084 唯一允许的推断）。
//
// 后者不是猜类型，而是确认一件事：JSON 字符串装不下这些字节，string() 交给编码器必然
// 变 U+FFFD（不可逆）。此时驱动没给声明可尊重，唯一的无损选择就是按字节出；合法 UTF-8
// 的字节仍按文本出（不因为"是 []byte"就改形态）。
func IsBinaryValue(typeName string, b []byte) bool {
	if IsBinaryColumnType(typeName) {
		return true
	}
	return typeName == "" && !utf8.Valid(b)
}

// normalizeTypeName 把 " raw( 16 ) " → "RAW"；"long raw" → "LONGRAW"。
func normalizeTypeName(name string) string {
	s := strings.ToUpper(strings.TrimSpace(name))
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = s[:i]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// EncodeBytes 把字节编成 base64（RFC 4648 标准表、带 padding）。
// 为什么是 base64 而不是 hex：同样的字节，hex 体积翻倍；agent 侧解码成本两者一样。
func EncodeBytes(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// BinaryValue 是二进制值的**出参形态**：`{"$b64":"AP+A/g=="}`（ADR-084）。
//
// 为什么不是裸 base64 字符串：字符串与普通文本在结果里长得一样，agent 只能靠 column_types
// 猜；而"驱动没说类型"（表达式列、sqlite 的 decltype 为空）时连猜都没得猜。让值自己带标签
// 就没有这个问题——而且与入参 `{"$b64":...}` 完全同构，读出的字节可以直接写回去。
// 代价是这一列的值不再是标量：agent 需要看形状（有 "$b64" 键的对象）而不是靠约定。
func BinaryValue(b []byte) any {
	return map[string]any{B64Key: EncodeBytes(b)}
}

// DecodeBinaryValue 从出参对象里取回字节（`{"$b64":"..."}`）。
//
// 给 agent 侧与测试用：形状不对就返回 false，不猜（普通对象不是二进制）。
func DecodeBinaryValue(v any) ([]byte, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return nil, false
	}
	s, ok := m[B64Key].(string)
	if !ok {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	return b, true
}

// ColumnTypeName 取 column_types 里第 j 列的类型名；越界或不是字符串 → 空串（"驱动没说"）。
func ColumnTypeName(columnTypes []any, j int) string {
	if j < 0 || j >= len(columnTypes) {
		return ""
	}
	s, _ := columnTypes[j].(string)
	return s
}
