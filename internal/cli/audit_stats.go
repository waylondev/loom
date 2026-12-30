// ADR-139：`loom audit stats` —— 从既有审计链派生的用量视图。
//
// 为什么是这个形状而不是"再加一份计数文件"：宿主已经逐条记录"谁调了哪条能力、结果如何"
// （05 §4 的哈希链）。agent 真正缺的不是数据，而是**汇总视图**：一个实例上平时用哪几条
// 能力、哪些条最容易失败。把这份视图从既有链里算出来，就同时拿到三件事——零新增状态、
// 不会与真实调用对不上、删掉本命令也不影响任何已有行为。
package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/audit"
	"github.com/waylondev/loom/internal/envelope"
)

// auditStatsRow 是一条能力的用量行。
type auditStatsRow struct {
	Command  string
	Instance string
	Calls    int // 尝试次数（invoke / write_invoke）
	Results  int // 结果事件数（invoke_result / write_result）
	Failures int // 结果事件里 exit_code != 0
	Durs     []int64
}

// newAuditStatsCmd: `loom audit stats`。
//
// 口径（都要自述，否则"23% 失败率"这种数字会被当成缺陷率而不是观测值）：
//   - calls 统计的是**尝试**事件（invoke / write_invoke），与审计配对口径一致；
//   - failures 只在**结果**事件上有意义（尝试事件没有 exit_code）；
//   - 两条都按 `--since` 过滤，且窗口内记录数与整份文件记录数分开给（ADR-114 同口径）。
func newAuditStatsCmd() *cobra.Command {
	var top int
	var sinceRaw string
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "从审计链汇总最常用的能力与失败分布（只读；不新增任何状态）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			auditPath := filepath.Join(env.home, "audit.jsonl")

			var since time.Time
			if cmd.Flags().Changed("since") {
				if sinceRaw == "" {
					envelope.Emit(envelope.Fail("audit.stats", "BAD_ARGUMENT",
						"--since 需要一个值：正时长（如 2h/30m）或 RFC3339 时间（如 2026-12-13T00:00:00Z）",
						envelope.ExitBadArgs, time.Since(start).Milliseconds()))
					return nil
				}
				s, serr := parseSince(sinceRaw, time.Now())
				if serr != nil {
					envelope.Emit(envelope.Fail("audit.stats", "BAD_ARGUMENT", serr.Error(),
						envelope.ExitBadArgs, time.Since(start).Milliseconds()))
					return nil
				}
				since = s
			}

			st, err := collectAuditStats(auditPath, since, top)
			if err != nil {
				envelope.Emit(envelope.Fail("audit.stats", "GENERIC",
					err.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			st["path"] = auditPath
			if !since.IsZero() {
				st["since"] = since.Format(time.RFC3339)
			}
			// 链是否完好是另一条查询（`loom audit verify`）；这里只声明"没顺手验链"，
			// 免得读者把"统计出来了"当成"链也没问题"。
			st["chain_verified"] = false
			st["note"] = "用量从审计链实时派生（不落第二份计数）；审计是采样（ADR-114），这些数是下界而非账本；链完整性请跑 loom audit verify"
			envelope.Emit(envelope.OK("audit.stats", "", "", st, time.Since(start).Milliseconds()))
			return nil
		},
	}
	cmd.Flags().IntVar(&top, "top", 20, "只列前 N 条能力（按调用次数降序；0 表示全列）")
	cmd.Flags().StringVar(&sinceRaw, "since", "",
		"统计起算点：相对时长（1h/30m）或 RFC3339 时间；不填=整份文件")
	return cmd
}

// collectAuditStats 扫一遍审计文件并汇总。
//
// 解析失败的行不静默跳过：计入 `unparsable` 并给 warning——"有行读不懂"与"没有这条记录"
// 是两件不同的事，前者意味着审计文件被人工编辑过或版本不兼容。
func collectAuditStats(path string, since time.Time, top int) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// 没有审计文件 = 一次调用都没有：给空视图而不是报错（首启即查是正常动作）。
			return map[string]any{
				"records":            0,
				"records_in_window":  0,
				"commands":           []any{},
				"commands_total":     0,
				"commands_truncated": false,
				"error_codes":        []any{},
				"error_codes_total":  0,
			}, nil
		}
		return nil, err
	}
	defer f.Close()

	// 分组键是"能力 + 实例"：同一能力在两个实例上是两行——只按能力名合并、再塞一个
	// 首个见到的实例名，就是拿 A 的读数为 B 的调用背书（读数会指错机器）。
	rows := map[string]*auditStatsRow{}
	codes := map[string]int{}
	total, inWindow, unparsable := 0, 0, 0

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var r audit.Record
		if jerr := json.Unmarshal(line, &r); jerr != nil {
			unparsable++
			continue
		}
		total++
		if !since.IsZero() && r.Time.Before(since) {
			continue
		}
		inWindow++

		key := r.Command + "\x00" + r.Instance
		switch r.Event {
		case audit.EventInvoke, audit.EventWriteInvoke:
			row := rows[key]
			if row == nil {
				row = &auditStatsRow{Command: r.Command, Instance: r.Instance}
				rows[key] = row
			}
			row.Calls++
		case audit.EventInvokeResult, audit.EventWriteResult:
			row := rows[key]
			if row == nil {
				row = &auditStatsRow{Command: r.Command, Instance: r.Instance}
				rows[key] = row
			}
			row.Results++
			if r.ExitCode != nil && *r.ExitCode != 0 {
				row.Failures++
				// 错误码不在记录里（记录的是 exit_code 这个数字）；用 exit_code 做直方图，
				// 与 `error.code` 的映射在 03 §3.1，这里不重新定义一遍。
				codes[strconv.Itoa(*r.ExitCode)]++
			}
			if r.DurationMS != nil {
				row.Durs = append(row.Durs, *r.DurationMS)
			}
		}
	}
	if serr := sc.Err(); serr != nil {
		return nil, serr
	}

	list := make([]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{
			"command":  row.Command,
			"calls":    row.Calls,
			"results":  row.Results,
			"failures": row.Failures,
		}
		if row.Instance != "" {
			item["instance"] = row.Instance
		}
		if len(row.Durs) > 0 {
			item["avg_ms"] = avgMS(row.Durs)
		}
		list = append(list, item)
	}
	// 排序：调用次数降序，同数按名字升序（同一份审计文件任何时候得到同一个顺序）。
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].(map[string]any), list[j].(map[string]any)
		ca, cb := a["calls"].(int), b["calls"].(int)
		if ca != cb {
			return ca > cb
		}
		if a["command"].(string) != b["command"].(string) {
			return a["command"].(string) < b["command"].(string)
		}
		// 同能力跨实例：按实例名升序，仍保证同一份文件任何时刻同一顺序。
		ia, _ := a["instance"].(string)
		ib, _ := b["instance"].(string)
		return ia < ib
	})
	commandsTotal := len(list)
	truncated := false
	if top > 0 && len(list) > top {
		list = list[:top]
		truncated = true
	}

	codeList := make([]any, 0, len(codes))
	for code, n := range codes {
		codeList = append(codeList, map[string]any{"exit_code": mustAtoi(code), "count": n})
	}
	sort.Slice(codeList, func(i, j int) bool {
		a, b := codeList[i].(map[string]any), codeList[j].(map[string]any)
		ca, cb := a["count"].(int), b["count"].(int)
		if ca != cb {
			return ca > cb
		}
		return a["exit_code"].(int) < b["exit_code"].(int)
	})

	out := map[string]any{
		"records":            total,
		"records_in_window":  inWindow,
		"commands":           list,
		"commands_total":     commandsTotal,
		"commands_truncated": truncated,
		"error_codes":        codeList,
		"error_codes_total":  len(codeList),
	}
	if unparsable > 0 {
		out["unparsable"] = unparsable
		out["warnings"] = []string{
			"审计文件里有 " + strconv.Itoa(unparsable) + " 行无法解析（被人为编辑过或版本不兼容）；统计只覆盖可解析的行",
		}
	}
	return out, nil
}

// avgMS 求均值（四舍五入到整数毫秒；样本为零由调用方排除）。
func avgMS(durs []int64) int64 {
	var sum int64
	for _, d := range durs {
		sum += d
	}
	return (sum + int64(len(durs))/2) / int64(len(durs))
}

// mustAtoi 只用于 error_codes 的键（键由 strconv.Itoa 生成，必可逆）。
func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
