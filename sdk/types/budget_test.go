package types

import (
	"strings"
	"testing"
)

func TestValueBytes(t *testing.T) {
	if ValueBytes(nil) != 4 {
		t.Fatalf("null 应算 4 字节")
	}
	if ValueBytes("abc") != 5 {
		t.Fatalf("字符串应算 len+2")
	}
	if ValueBytes([]byte("abcd")) != 4 {
		t.Fatalf("二进制按长度")
	}
	if ValueBytes(12) != 2 {
		t.Fatalf("数字按 fmt.Sprint 长度")
	}
}

func TestRowBytes(t *testing.T) {
	r := []any{"abcdefgh", 42}
	// 1(逗号) + 10 + 2 = 13
	if got := RowBytes(r); got != 13 {
		t.Fatalf("RowBytes=%d want 13", got)
	}
}

func TestBudgetRows(t *testing.T) {
	rows := []any{
		[]any{"1111"},
		[]any{"2222"},
		[]any{"3333"},
	}
	// 每行 6 字节（无逗号）；预算 15 → 保留前 2 行（12 ≤ 15），第 3 行会到 18
	got, used, cut := BudgetRows(rows, 15)
	if len(got) != 2 || !cut || used != 12 {
		t.Fatalf("len=%d used=%d cut=%v", len(got), used, cut)
	}
	// 预算 0 = 不限
	got2, _, cut2 := BudgetRows(rows, 0)
	if len(got2) != 3 || cut2 {
		t.Fatalf("maxBytes=0 应不限")
	}
	// 第一行就超预算 → 返回 0 行且标记被裁（不能"为了凑够一行"越界）
	got3, _, cut3 := BudgetRows(rows, 5)
	if len(got3) != 0 || !cut3 {
		t.Fatalf("首行超预算应返回 0 行")
	}
}

func TestBudgetRowsDocuments(t *testing.T) {
	docs := []any{
		map[string]any{"a": "x"},
		map[string]any{"b": "yyyy"},
	}
	got, _, cut := BudgetRows(docs, 10)
	if !cut || len(got) != 1 {
		t.Fatalf("documents 预算裁剪失败: len=%d cut=%v", len(got), cut)
	}
}

// TestTruncWarnings 截断自述两份文案：六个 db 驱动共用，措辞里必须带单位、上限与下一步
// （ADR-116：truncated=true 而 warnings 为空，等于让 agent 猜"是只剩这些，还是还有没给"）。
func TestTruncWarnings(t *testing.T) {
	row := TruncRowWarning(1000, "行")
	for _, want := range []string{"1000 行", "max_rows=1000", "--max-rows 0 表示不限", "更多行未返回"} {
		if !strings.Contains(row, want) {
			t.Fatalf("行数截断文案缺少 %q：%s", want, row)
		}
	}
	doc := TruncRowWarning(3, "文档")
	if !strings.Contains(doc, "3 文档") || !strings.Contains(doc, "更多文档未返回") {
		t.Fatalf("文档单位文案不对：%s", doc)
	}
	by := TruncBytesWarning(1024, 7, 900, "行")
	for _, want := range []string{"--max-bytes=1024", "7 行", "900 字节", "分页取"} {
		if !strings.Contains(by, want) {
			t.Fatalf("字节截断文案缺少 %q：%s", want, by)
		}
	}
}
