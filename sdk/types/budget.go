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

// TruncRowWarning 是"行数被截断"的自述文案（ADR-116）：六个 db 驱动共用同一句，
// unit 是结果单位（"行"/"文档"）。口径只有一条：truncated=true 时必须有这条 warnings——
// 只翻标志不说话，agent 只能猜"是只剩这些，还是还有没给"。
func TruncRowWarning(maxRows int, unit string) string {
	return fmt.Sprintf(
		"结果被截断：只返回前 %d %s（max_rows=%d），还有更多%s未返回；调大 --max-rows 可提高上限，--max-rows 0 表示不限。",
		maxRows, unit, maxRows, unit)
}

// TruncBytesWarning 是"字节上限被截断"的自述文案（ADR-116），unit 同上。
func TruncBytesWarning(maxBytes, count, used int, unit string) string {
	return fmt.Sprintf(
		"结果按字节上限截断：--max-bytes=%d，已返回 %d %s / 约 %d 字节；下一条放不下就停了。要更多请调大 --max-bytes，或分页取。",
		maxBytes, count, unit, used)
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
