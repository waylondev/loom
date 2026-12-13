package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// pluginCheckResult 是 `plugin check` 的结果形状（03 §2.3 豁免命令 → instance/plugin 为空串）。
type pluginCheckResult struct {
	Dir    string           `json:"dir"`
	Plugin string           `json:"plugin"`
	Failed int              `json:"failed"`
	Warned int              `json:"warned"`
	Checks []registry.Issue `json:"checks"`
}

// newPluginCheckCmd: `loom plugin check [--dir ./mydb] [--strict]`（04 §7，ADR-052）。
//
// 只读：不建连、不执行任何能力，只核对"这个插件的几份事实是否互相兑现"——
// plugin.yaml ↔ 二进制 manifest ↔ 声明内部（capabilities / schemas / boundaries / 写能力）。
//
// 默认**只报告**（ok=true，退出 0，把判断权留给作者）；
// `--strict` 时若有 fail 项则以 MANIFEST_MISMATCH(4) 失败退出，供 CI 当闸门用。
func newPluginCheckCmd() *cobra.Command {
	var dir string
	var strict bool
	c := &cobra.Command{
		Use:   "check [--dir ./mydb] [--strict]",
		Short: "按契约自检插件声明（只读，不执行调用）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			abs := resolveDir(dir)

			p, err := loadPluginYAML(abs)
			if err != nil {
				emitToolFail("plugin.check", "BAD_ARGUMENT", "读 plugin.yaml 失败: "+err.Error(), start)
				return nil
			}
			if err := validatePluginYAML(p); err != nil {
				emitToolFail("plugin.check", "BAD_ARGUMENT", err.Error(), start)
				return nil
			}

			binName := registry.BinaryName(p.Kind, p.Driver)
			bin := filepath.Join(abs, binName)
			if st, err := os.Stat(bin); err != nil || st.IsDir() {
				emitToolFail("plugin.check", "BAD_ARGUMENT",
					"二进制未构建: "+bin+"（先 loom plugin build --dir "+abs+"）", start)
				return nil
			}

			// ① 二进制内 manifest：Validate 是闸门，能读出即意味着它自洽。
			m, merr := registry.ReadManifest(bin, nil)
			if merr != nil {
				emitToolFail("plugin.check", "PLUGIN_UNAVAILABLE",
					"manifest 校验失败: "+merr.Error(), start)
				return nil
			}
			checks := []registry.Issue{{
				Check: "manifest-validate", Status: registry.IssuePass,
				Detail: "manifest 自洽（04 §3）",
			}}

			// ② SDK 版本：与宿主不一致的插件装不进来，体检要提前暴露。
			if m.SDKVersion == types.SDKVersion {
				checks = append(checks, registry.Issue{Check: "sdk-version", Status: registry.IssuePass,
					Detail: "sdk_version = " + m.SDKVersion})
			} else {
				checks = append(checks, registry.Issue{Check: "sdk-version", Status: registry.IssueFail,
					Detail: fmt.Sprintf("sdk_version=%q 但宿主要求 %q", m.SDKVersion, types.SDKVersion)})
			}

			// ③ plugin.yaml ↔ manifest（ADR-048 同一条对账规则，安装时是闸门、这里是体检）。
			if rerr := reconcileManifest(p, m); rerr != nil {
				checks = append(checks, registry.Issue{Check: "yaml-manifest", Status: registry.IssueFail,
					Detail: rerr.Error()})
			} else {
				checks = append(checks, registry.Issue{Check: "yaml-manifest", Status: registry.IssuePass,
					Detail: "plugin.yaml 与二进制 manifest 描述同一个插件（ADR-048）"})
			}

			// ④ 声明内部的自洽体检（schemas 覆盖 / 边界参数兑现 / 写能力分类）。
			checks = append(checks, m.Audit()...)

			res := pluginCheckResult{Dir: abs, Plugin: p.Kind + ":" + p.Driver, Checks: checks}
			var failedDetails []string
			for _, it := range checks {
				switch it.Status {
				case registry.IssueFail:
					res.Failed++
					failedDetails = append(failedDetails, it.Check+": "+it.Detail)
				case registry.IssueWarn:
					res.Warned++
				}
			}

			if strict && res.Failed > 0 {
				emitToolFail("plugin.check", string(types.ErrManifestMismatch),
					fmt.Sprintf("%d 项检查未通过: %s", res.Failed, strings.Join(failedDetails, "; ")), start)
				return nil
			}

			envelope.Emit(envelope.OK("plugin.check", "", "", res, time.Since(start).Milliseconds()))
			return nil
		},
	}
	pluginToolFlags(c, &dir)
	c.Flags().BoolVar(&strict, "strict", false, "有未通过项时以 MANIFEST_MISMATCH 失败退出（CI 闸门用）")
	return c
}
