package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// ADR-137：候选清单必须截断，且**如实标注**截断（commands_total + commands_truncated）。
// 1307 条能力的全量清单塞进一个拼错命令名的信封就是 56 KB —— agent 的上下文被一个
// 拼写错误占满，而清单的用途只是"指出最接近的那几个"。

func manyNames(n int) []string {
	names := make([]string, n)
	for i := 0; i < n; i++ {
		names[i] = "cap" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + "." + itoa(i)
	}
	return names
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestCapNamesTruncatesAndReportsTotal(t *testing.T) {
	names := manyNames(commandListLimit + 17)
	list, total, trunc := capNames(names)
	if !trunc || total != len(names) || len(list) != commandListLimit {
		t.Fatalf("截断不对: len=%d total=%d trunc=%v", len(list), total, trunc)
	}
	// 不超限时不标注（"没有截断"不该多出两个字段）。
	small := names[:commandListLimit]
	if _, _, trunc := capNames(small); trunc {
		t.Fatalf("未超限时不该标 truncated")
	}
}

func TestApplyVerbHintTruncatesBothHintAndMessage(t *testing.T) {
	root := &cobra.Command{Use: "loom"}
	group := &cobra.Command{Use: "http", RunE: func(*cobra.Command, []string) error { return nil }}
	for _, n := range manyNames(200) {
		group.AddCommand(&cobra.Command{Use: n, RunE: func(*cobra.Command, []string) error { return nil }})
	}
	root.AddCommand(group)

	msg := verbMessage(group, "qery")
	if len(msg) > 4000 {
		t.Fatalf("message 没截断，长度 %d", len(msg))
	}
	if !strings.Contains(msg, "完整清单见 loom http --help") {
		t.Fatalf("message 应给出完整清单的入口: %s", msg[:200])
	}
}
