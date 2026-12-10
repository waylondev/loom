package types

import "fmt"

// 结果字节预算（ADR-097）：行数上限挡不住"一行很大"——`SELECT *` 碰到一个 500 KB
// 的文本/JSON 列时，max_rows=1000 等于没有上限，信封直接长到 MB 级，把 agent 的
// 上下文撑爆。所以 db 族的 query 再加一条**字节**上限：给定时按行累计，超预算即停，
// 并如实标注 truncated + warnings（与 ADR-087 的"不静默截断"同一条规矩）。

// ValueBytes 估算单个值序列化后的字节数（保守：字符串/二进制按长度，其余按 fmt 文本）。
func ValueBytes(v any) int {
	switch x := v.(type) {
	case nil:
		return 4 // null
	case string:
		return len(x) + 2 // 引号占位
	case []byte:
		return len(x)
	default:
		return len(fmt.Sprint(x))
	}
}

// RowBytes 估算一行的字节数（各值之和 + 分隔符）。
func RowBytes(row []any) int {
	n := len(row) - 1 // 分隔符：n 个值之间 n-1 个逗号（n<=1 时为 0）
	if n < 0 {
		n = 0
	}
	for _, v := range row {
		n += ValueBytes(v)
	}
	return n
}

// BudgetRows 按字节预算裁剪行：返回保留的行、已用字节、是否被裁。
// maxBytes<=0 表示不限（原样返回）。
func BudgetRows(rows []any, maxBytes int) ([]any, int, bool) {
	if maxBytes <= 0 {
		used := 0
		for _, r := range rows {
			used += rowBytesAny(r)
		}
		return rows, used, false
	}
	used := 0
	for i, r := range rows {
		b := rowBytesAny(r)
		if used+b > maxBytes {
			return rows[:i], used, true
		}
		used += b
	}
	return rows, used, false
}

func rowBytesAny(r any) int {
	switch x := r.(type) {
	case []any:
		return RowBytes(x)
	case map[string]any:
		n := 0
		for k, v := range x {
			n += len(k) + ValueBytes(v) + 2
		}
		return n
	default:
		return ValueBytes(x)
	}
}
