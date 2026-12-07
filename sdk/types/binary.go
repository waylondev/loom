// 二进制列的判定与编码：一份事实，四个 SQL 驱动共用。
//
// 为什么这件事在 SDK 而不是各驱动里各写一份：它回答的不是"这个方言有哪些类型"
// （那是驱动的事），而是**"JSON 里怎么表达字节"这条协议**——值是数据，JSON 没有
// 字节类型，唯一无损表达是 base64。四个驱动若各写一张类型名表，必然漂移
// （同一个 BLOB 在 sqlite 叫 BLOB、在 PG 叫 bytea、在 Oracle 叫 RAW），
// 而 agent 侧要面对的是同一条规则：**column_types 说是二进制列，值就是 base64**。
package types

import (
	"encoding/base64"
	"strings"
	"unicode"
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
// 空串（驱动没说）不是二进制：没信息时保持原来的字符串形态，不猜。
func IsBinaryColumnType(name string) bool {
	return binaryTypeNames[normalizeTypeName(name)]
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
// 为什么不需要额外前缀：column_types 已经说了这列是二进制，值不需要自己带标签——
// 给值加前缀会侵入数据本身（普通文本恰好以那个前缀开头就无法区分）。
func EncodeBytes(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// BinaryColumns 把出参里的 column_types（元素是驱动自述类型名，未给时是空串）
// 译成"这一列要不要按 base64 出"，与列同序。
func BinaryColumns(columnTypes []any) []bool {
	out := make([]bool, len(columnTypes))
	for j, t := range columnTypes {
		if s, ok := t.(string); ok {
			out[j] = IsBinaryColumnType(s)
		}
	}
	return out
}
