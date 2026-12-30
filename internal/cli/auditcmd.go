package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/audit"
	"github.com/waylondev/loom/internal/envelope"
)

// newAuditCmd: `loom audit verify` 与 `loom audit`（豁免命令）。
// verify：校验审计哈希链；无子命令：列出最近审计记录（--limit）。
func newAuditCmd() *cobra.Command {
	var limit int
	root := &cobra.Command{
		Use:   "audit",
		Short: "审计记录检索与校验",
	}
	root.PersistentFlags().IntVar(&limit, "limit", 20, "最近 N 条记录")

	verify := &cobra.Command{
		Use:   "verify",
		Short: "校验审计哈希链完整性与调用配对",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			auditPath := filepath.Join(env.home, "audit.jsonl")

			st, err := audit.New(auditPath)
			if err != nil {
				envelope.Emit(envelope.Fail("audit.verify", "GENERIC",
					err.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			count, badLine, verr := st.Verify()
			if verr != nil {
				envelope.Emit(envelope.Fail("audit.verify", "GENERIC",
					"audit chain broken: "+verr.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			// 链 valid 只证明"没被改过"；配对数是另一条不变式（ADR-114/115）。
			// --since 让"升级之后是否健康"脱离历史欠账。
			var since time.Time
			var sinceNote string
			if cmd.Flags().Changed("since") {
				raw := cmd.Flags().Lookup("since").Value.String()
				// 显式传空串（`--since ""`）与 `--since 0s` 一样是误用：不能静默当"无窗口"。
				if raw == "" {
					envelope.Emit(envelope.Fail("audit.verify", "BAD_ARGUMENT",
						"--since 需要一个值：正时长（如 2h/30m）或 RFC3339 时间（如 2026-12-13T00:00:00Z）",
						envelope.ExitBadArgs, time.Since(start).Milliseconds()))
					return nil
				}
				s, serr := parseSince(raw, time.Now())
				if serr != nil {
					envelope.Emit(envelope.Fail("audit.verify", "BAD_ARGUMENT", serr.Error(),
						envelope.ExitBadArgs, time.Since(start).Milliseconds()))
					return nil
				}
				since = s
				sinceNote = s.Format(time.RFC3339)
			}
			ps, perr := st.Pairing(since)
			pairing := map[string]any{
				"attempt":      ps.Attempt,
				"result":       ps.Result,
				"attempt_only": ps.AttemptOnly,
				"result_only":  ps.ResultOnly,
				"balanced":     ps.Balanced(),
			}
			result := map[string]any{
				"path":     auditPath,
				"records":  count, // 链校验范围：整份文件
				"valid":    true,
				"bad_line": badLine,
				"pairing":  pairing,
			}
			if sinceNote != "" {
				pairing["since"] = sinceNote
				// records 是整份文件（链的范围），窗口内的配对是另一个口径；
				// 同信封里必须显式给出窗口内记录数，避免被读成"窗口内 records 条"。
				result["records_in_window"] = ps.Attempt + ps.Result
			}
			e := envelope.OK("audit.verify", "", "", result, time.Since(start).Milliseconds())
			if perr != nil {
				e.Warnings = append(e.Warnings, "audit: pairing scan failed: "+perr.Error())
			} else if !ps.Balanced() {
				e.Warnings = append(e.Warnings, fmt.Sprintf(
					"audit: %d 条有尝试无结果、%d 条有结果无尝试（链本身 valid；按配对统计的调用方应排除这些）",
					ps.AttemptOnly, ps.ResultOnly))
			}
			envelope.Emit(e)
			return nil
		},
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "列出最近审计记录",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			auditPath := filepath.Join(env.home, "audit.jsonl")
			records, rerr := readAuditTail(auditPath, limit)
			if rerr != nil {
				envelope.Emit(envelope.Fail("audit.list", "GENERIC",
					rerr.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("audit.list", "", "", map[string]any{
				"path":    auditPath,
				"records": records,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}

	verify.Flags().String("since", "",
		"配对统计的起算点：相对时长（1h/30m，表示最近这么久）或 RFC3339 时间（2026-12-13T00:00:00Z）；不填=整份文件")

	root.AddCommand(list, verify, newAuditExportCmd(), newAuditStatsCmd())
	attachGroupRunE(root)
	return root
}

// newAuditExportCmd: `loom audit export --out <path>`。
//
// 契约（05 §4.3 / 09 §8.34）：loom **只保证完整导出 + 链尾可校验**，不实现保留策略、不删任何记录。
// 因此导出是"整链逐字节副本"：不裁剪、不过滤、不重排、不重写 hash——副本用 `loom audit verify`
// 在原路径外也能重放校验（同一套 compactJSON 规则）。轮转 / 归档 / 送 OTel 全部交给外部工具，
// 宿主不长出"保留 N 天 / 滚动 N MB"这类策略（§1.1 零号原则）。
func newAuditExportCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "把审计链整体导出为 JSONL 副本（不改写、不裁剪；轮转与保留交给外部工具）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			src := filepath.Join(env.home, "audit.jsonl")

			if out == "" {
				envelope.Emit(envelope.Fail("audit.export", "USAGE",
					"export requires --out <path>", envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			res, err := exportAudit(src, out)
			if err != nil {
				code := "GENERIC"
				exit := envelope.ExitGeneric
				if errors.Is(err, errExportOntoSelf) {
					code, exit = "USAGE", envelope.ExitBadArgs
				}
				envelope.Emit(envelope.Fail("audit.export", code,
					err.Error(), exit, time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("audit.export", "", "", res, time.Since(start).Milliseconds()))
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "导出目标路径（必填；不得等于审计文件本身）")
	return cmd
}

var errExportOntoSelf = errors.New("export target must not be the audit file itself")

// exportAudit 把 src 逐字节复制到 out（临时文件 + rename，避免半截副本被当成完整导出），
// 并返回副本的自证信息：记录数、字节数、sha256、链尾 hash、链是否有效。
func exportAudit(src, out string) (map[string]any, error) {
	srcAbs, err := filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	outAbs, err := filepath.Abs(out)
	if err != nil {
		return nil, err
	}
	if srcAbs == outAbs {
		return nil, errExportOntoSelf
	}

	data, rerr := os.ReadFile(srcAbs)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return nil, rerr
	}
	if errors.Is(rerr, os.ErrNotExist) {
		data = nil // 无审计文件 = 空链，导出一个空副本
	}

	if err := os.MkdirAll(filepath.Dir(outAbs), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(outAbs), ".audit-export-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后这里是空操作
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil { // 审计副本含入参摘要，沿用 0600
		return nil, err
	}
	if err := os.Rename(tmpName, outAbs); err != nil {
		return nil, err
	}

	sum := sha256.Sum256(data)
	records, firstHash, lastHash := auditLineStats(data)

	chainValid, badLine := true, 0
	if len(data) > 0 {
		st, nerr := audit.New(srcAbs)
		if nerr != nil {
			return nil, nerr
		}
		if n, bad, verr := st.Verify(); verr != nil {
			chainValid, badLine = false, bad
			if n == 0 {
				badLine = 1
			}
		}
	}

	return map[string]any{
		"path":           outAbs,
		"source":         srcAbs,
		"records":        records,
		"bytes":          len(data),
		"sha256":         hex.EncodeToString(sum[:]),
		"first_hash":     firstHash,
		"last_hash":      lastHash,
		"chain_valid":    chainValid,
		"chain_bad_line": badLine,
	}, nil
}

// auditLineStats 按行数出 (记录数, 首条 hash, 末条 hash)；坏行跳过但不影响计数口径（Verify 才是裁决）。
func auditLineStats(data []byte) (int, string, string) {
	var records int
	var first, last string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r audit.Record
		if err := jsonUnmarshal([]byte(line), &r); err != nil {
			continue
		}
		records++
		if first == "" {
			first = r.Hash
		}
		last = r.Hash
	}
	return records, first, last
}

// readAuditTail 读审计文件尾部 N 条（逆序 or 顺序：按行时间正序取最后 limit）。
func readAuditTail(path string, limit int) ([]map[string]any, error) {
	lines, err := readLastLines(path, limit)
	if err != nil {
		return nil, err
	}
	records := []map[string]any{}
	for _, line := range lines {
		var r audit.Record
		if jerr := jsonUnmarshal([]byte(line), &r); jerr != nil {
			continue
		}
		records = append(records, map[string]any{
			"time":     r.Time,
			"event":    r.Event,
			"instance": r.Instance,
			"plugin":   r.Plugin,
			"command":  r.Command,
			"detail":   r.Detail,
			"hash":     r.Hash,
		})
	}
	return records, nil
}

// parseSince 解析 `audit verify --since`（ADR-114）：
//   - Go duration（30m / 2h / 24h）→ 最近这么久；
//   - RFC3339 时间 → 绝对起算点（本地时钟解析，带时区则按给定时区）。
//
// 只接受这两种写法：其它格式回 BAD_ARGUMENT（不猜"昨天""上周"这种自然语言）。
func parseSince(v string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(v); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("--since 需要一个正值：正时长（如 2h/30m）或 RFC3339 时间（如 2026-12-13T00:00:00Z），收到 %q", v)
		}
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	// 只有一条文案模板：值不对（2H/昨天）与值不合法（0s/-1h）都由调用方从同一句话读懂。
	return time.Time{}, fmt.Errorf("--since 需要一个正值：正时长（如 2h/30m）或 RFC3339 时间（如 2026-12-13T00:00:00Z），收到 %q", v)
}
