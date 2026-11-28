package cli

import (
	"path/filepath"
	"time"

	"github.com/loom-cli/loom/internal/audit"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/spf13/cobra"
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
		Short: "校验审计哈希链完整性",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			auditPath := filepath.Join(env.home, "audit.jsonl")

			st, err := audit.New(auditPath)
			if err != nil {
				envelope.Emit(envelope.Fail("audit.verify", "GENERIC",
					"open audit store failed: "+err.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			count, badLine, verr := st.Verify()
			if verr != nil {
				envelope.Emit(envelope.Fail("audit.verify", "GENERIC",
					"audit chain broken: "+verr.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("audit.verify", "", "", map[string]any{
				"path":       auditPath,
				"records":    count,
				"valid":      true,
				"bad_line":   badLine,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "列出最近审计记录",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			auditPath := filepath.Join(env.home, "audit.jsonl")
			records, rerr := readAuditTail(auditPath, limit)
			if rerr != nil {
				envelope.Emit(envelope.Fail("audit.list", "GENERIC",
					"read audit failed: "+rerr.Error(), envelope.ExitGeneric, time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("audit.list", "", "", map[string]any{
				"path":    auditPath,
				"records": records,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}

	root.AddCommand(list, verify)
	return root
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
			"time":    r.Time,
			"event":   r.Event,
			"instance": r.Instance,
			"plugin":  r.Plugin,
			"command": r.Command,
			"detail":  r.Detail,
			"hash":    r.Hash,
		})
	}
	return records, nil
}