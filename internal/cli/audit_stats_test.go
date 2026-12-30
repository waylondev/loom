// ADR-139：`loom audit stats` 的边界。
//
// 这个命令的价值全在"口径说清楚"：calls 是尝试、failures 只在结果事件上有意义、
// 截断要自述、解析不了的行不能静默丢。所以测试按这四条各钉一格。
package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/waylondev/loom/internal/audit"
)

// writeAuditFile 造一份审计文件（不做链哈希：stats 不验链，那是 verify 的事）。
func writeAuditFile(t *testing.T, recs []audit.Record) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "audit.jsonl")
	var b strings.Builder
	for _, r := range recs {
		line, err := statsJSONLine(r)
		if err != nil {
			t.Fatalf("序列化记录: %v", err)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("写审计文件: %v", err)
	}
	return p
}

func statsJSONLine(r audit.Record) (string, error) {
	b, err := json.Marshal(r)
	return string(b), err
}

func intPtr(n int) *int { return &n }

func TestAuditStatsCountsAttemptsAndFailures(t *testing.T) {
	now := time.Now()
	code := func(n int) *int { return &n }
	dur := func(n int64) *int64 { return &n }
	recs := []audit.Record{
		{Time: now, Event: audit.EventInvoke, Command: "http.get", Instance: "app"},
		{Time: now, Event: audit.EventInvokeResult, Command: "http.get", Instance: "app", ExitCode: code(0), DurationMS: dur(12)},
		{Time: now, Event: audit.EventInvoke, Command: "http.get", Instance: "app"},
		{Time: now, Event: audit.EventInvokeResult, Command: "http.get", Instance: "app", ExitCode: code(0), DurationMS: dur(18)},
		{Time: now, Event: audit.EventWriteInvoke, Command: "http.send", Instance: "app"},
		{Time: now, Event: audit.EventWriteResult, Command: "http.send", Instance: "app", ExitCode: code(5), DurationMS: dur(40)},
		{Time: now, Event: audit.EventInvoke, Command: "file.open", Instance: "f"},
		{Time: now, Event: audit.EventInvokeResult, Command: "file.open", Instance: "f", ExitCode: code(0), DurationMS: dur(3)},
	}
	p := writeAuditFile(t, recs)

	out, err := collectAuditStats(p, time.Time{}, 0)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if out["records"].(int) != len(recs) {
		t.Fatalf("records = %v，应为 %d", out["records"], len(recs))
	}
	list := out["commands"].([]any)
	if len(list) != 3 {
		t.Fatalf("commands 行数 = %d，应为 3（%v）", len(list), list)
	}
	// 调用次数降序：http.get(2) → file.open(1) / http.send(1)，同数按名字升序。
	first := list[0].(map[string]any)
	if first["command"] != "http.get" || first["calls"].(int) != 2 || first["failures"].(int) != 0 {
		t.Fatalf("第一行不对: %v", first)
	}
	if first["avg_ms"].(int64) != 15 {
		t.Fatalf("avg_ms = %v，应为 (12+18)/2=15", first["avg_ms"])
	}
	second := list[1].(map[string]any)
	if second["command"] != "file.open" {
		t.Fatalf("同次数应按名字升序: %v", list[1])
	}
	send := list[2].(map[string]any)
	if send["failures"].(int) != 1 {
		t.Fatalf("失败计数不对: %v", send)
	}
	// 错误分布用 exit_code（记录里只有这个数字），不重新定义 error.code。
	codes := out["error_codes"].([]any)
	if len(codes) != 1 || codes[0].(map[string]any)["exit_code"].(int) != 5 {
		t.Fatalf("error_codes 不对: %v", codes)
	}
	if out["commands_truncated"].(bool) {
		t.Fatalf("未超 --top 不应标截断")
	}
}

func TestAuditStatsTopTruncationSelfDescribes(t *testing.T) {
	now := time.Now()
	var recs []audit.Record
	for _, name := range []string{"db.query", "db.write", "file.open", "http.get"} {
		recs = append(recs, audit.Record{Time: now, Event: audit.EventInvoke, Command: name})
	}
	p := writeAuditFile(t, recs)

	out, err := collectAuditStats(p, time.Time{}, 2)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if got := len(out["commands"].([]any)); got != 2 {
		t.Fatalf("--top 2 应只列 2 行，实际 %d", got)
	}
	// 截断必须自述：只给前 2 行而不说总数，读者会以为这个实例只用过 2 条能力（ADR-137 同口径）。
	if out["commands_total"].(int) != 4 || !out["commands_truncated"].(bool) {
		t.Fatalf("截断自述缺失: total=%v truncated=%v", out["commands_total"], out["commands_truncated"])
	}
}

func TestAuditStatsSinceWindow(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	recs := []audit.Record{
		{Time: old, Event: audit.EventInvoke, Command: "file.open"},
		{Time: old, Event: audit.EventInvokeResult, Command: "file.open", ExitCode: intPtr(0)},
		{Time: recent, Event: audit.EventInvoke, Command: "http.get"},
	}
	p := writeAuditFile(t, recs)

	out, err := collectAuditStats(p, time.Now().Add(-24*time.Hour), 0)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	// 整份文件 3 条、窗口内 1 条：两个数分开给（与 audit verify --since 同口径）。
	if out["records"].(int) != 3 || out["records_in_window"].(int) != 1 {
		t.Fatalf("窗口口径不对: records=%v in_window=%v", out["records"], out["records_in_window"])
	}
	list := out["commands"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["command"] != "http.get" {
		t.Fatalf("窗口内应只剩 http.get: %v", list)
	}
}

func TestAuditStatsMissingFileIsEmptyView(t *testing.T) {
	out, err := collectAuditStats(filepath.Join(t.TempDir(), "nope.jsonl"), time.Time{}, 20)
	if err != nil {
		t.Fatalf("首次查询不该报错: %v", err)
	}
	if out["records"].(int) != 0 || len(out["commands"].([]any)) != 0 {
		t.Fatalf("空审计应给空视图: %v", out)
	}
}

func TestAuditStatsUnparsableLinesAreReported(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "audit.jsonl")
	body := `{"version":1,"event":"invoke","command":"http.get"}
not-json
`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("写文件: %v", err)
	}
	out, err := collectAuditStats(p, time.Time{}, 0)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	// 静默跳过 = 让"审计文件被编辑过"这件事消失；必须计入并给 warning。
	if out["unparsable"].(int) != 1 {
		t.Fatalf("unparsable = %v，应为 1", out["unparsable"])
	}
	if ws, _ := out["warnings"].([]string); len(ws) != 1 {
		t.Fatalf("缺 warning: %v", out["warnings"])
	}
}

// 同一能力在两个实例上调用：必须两行，而不是合并成一行再标上"首个见到的实例"。
// 只按能力名合并 = 拿 A 的读数为 B 的调用背书，读数会把 agent 指到错的机器上。
func TestAuditStatsSplitsByInstance(t *testing.T) {
	now := time.Now()
	recs := []audit.Record{
		{Time: now, Event: audit.EventInvoke, Command: "http.get", Instance: "a"},
		{Time: now, Event: audit.EventInvokeResult, Command: "http.get", Instance: "a", ExitCode: intPtr(0)},
		{Time: now, Event: audit.EventInvoke, Command: "http.get", Instance: "b"},
		{Time: now, Event: audit.EventInvokeResult, Command: "http.get", Instance: "b", ExitCode: intPtr(5)},
	}
	p := writeAuditFile(t, recs)
	out, err := collectAuditStats(p, time.Time{}, 0)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	list := out["commands"].([]any)
	if len(list) != 2 {
		t.Fatalf("应拆成 2 行（每实例一行），实际 %d：%v", len(list), list)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	// 同 calls（各 1）时按实例名升序：a 在前，且失败数各自独立。
	if first["instance"] != "a" || first["failures"].(int) != 0 {
		t.Fatalf("第一行应是实例 a 且 0 失败: %v", first)
	}
	if second["instance"] != "b" || second["failures"].(int) != 1 {
		t.Fatalf("第二行应是实例 b 且 1 失败: %v", second)
	}
}
