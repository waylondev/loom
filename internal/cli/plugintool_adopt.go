package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// newPluginAdoptCmd: `loom plugin adopt [<kind:driver>|--all] [--dir <plugin-dir>]`（ADR-051）。
//
// 把**已经在插件目录里、但没有 index 登记**的二进制补登记进 index.json——即
// "从物理事实反补登记事实"。这是 ADR-049 对账的正确修复动作：status 看见 orphan 之后，
// 人要么删掉它，要么让它成为正式安装（有哈希基线、此后被替换会被发现）。
//
// 与 `plugin install` 的分工：
//   - install 从**源码目录**（plugin.yaml + 构建产物）走进来，能对账 yaml ↔ manifest（ADR-048）；
//   - adopt 从**已部署产物**走回来，没有 yaml，唯一能对账的是"文件名"↔"manifest 自述"。
//
// adopt 登记的是**当下这个文件的内容哈希**：它不证明来源可信（06 §3 明说哈希不是签名），
// 它只建立一个"此后不许悄悄变"的基线。
func newPluginAdoptCmd() *cobra.Command {
	var dir string
	var all bool
	c := &cobra.Command{
		Use:   "adopt [<kind:driver>|--all] [--dir <plugin-dir>]",
		Short: "把目录里已部署但未登记的插件补登记进 index.json",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			if len(args) == 0 && !all {
				emitToolFail("plugin.adopt", "BAD_ARGUMENT",
					"给出 <kind:driver>（如 db:file）或 --all", start)
				return nil
			}
			if len(args) > 0 && all {
				emitToolFail("plugin.adopt", "BAD_ARGUMENT",
					"--all 与具体 <kind:driver> 不能同时给", start)
				return nil
			}
			pdir := env.pluginDir
			if dir != "" {
				pdir = resolveDir(dir)
			}

			// 目标文件集合：显式 ref 时按命名规则推文件名；--all 时扫整个目录。
			targets := []string{}
			if all {
				targets = registry.PluginBinaries(pdir)
			} else {
				kind, driver, perr := parseRef(args[0])
				if perr != nil {
					emitToolFail("plugin.adopt", "BAD_ARGUMENT", perr.Error(), start)
					return nil
				}
				targets = []string{filepath.Join(pdir, registry.BinaryName(kind, driver))}
			}

			idxPath := filepath.Join(env.home, "index.json")
			idx, err := registry.LoadIndex(idxPath)
			if err != nil {
				emitToolFail("plugin.adopt", "GENERIC", "读 index.json 失败: "+err.Error(), start)
				return nil
			}

			adopted := []map[string]any{}
			skipped := []map[string]any{}
			for _, bin := range targets {
				if _, statErr := os.Stat(bin); statErr != nil {
					skipped = append(skipped, map[string]any{
						"binary": bin, "reason": "文件不存在",
					})
					continue
				}
				m, merr := registry.ReadManifest(bin, nil)
				if merr != nil {
					skipped = append(skipped, map[string]any{
						"binary": filepath.Base(bin), "reason": "manifest 校验失败: " + merr.Error(),
					})
					continue
				}
				sum, serr := registry.SHA256File(bin)
				if serr != nil {
					skipped = append(skipped, map[string]any{
						"binary": filepath.Base(bin), "reason": "计算 sha256 失败: " + serr.Error(),
					})
					continue
				}
				ref := m.Kind + ":" + m.Driver
				var prev *registry.IndexEntry
				if e, ok := idx.Plugins[ref]; ok {
					prev = &e
				}
				if reason := adoptSkip(filepath.Base(bin), m, prev, sum); reason != "" {
					skipped = append(skipped, map[string]any{
						"binary": filepath.Base(bin), "plugin": ref, "reason": reason,
					})
					continue
				}
				idx.Plugins[ref] = registry.IndexEntry{
					Kind:        m.Kind,
					Driver:      m.Driver,
					Binary:      filepath.Base(bin),
					Version:     m.Version,
					SDKVersion:  m.SDKVersion,
					SHA256:      sum,
					InstalledAt: nowUTCStr(),
				}
				adopted = append(adopted, map[string]any{
					"plugin":  ref,
					"binary":  filepath.Base(bin),
					"version": m.Version,
					"sha256":  sum,
				})
			}

			if len(adopted) > 0 {
				if err := registry.SaveIndex(idxPath, idx); err != nil {
					emitToolFail("plugin.adopt", "GENERIC", "写 index.json 失败: "+err.Error(), start)
					return nil
				}
			}

			out := envelope.OK("plugin.adopt", "", "", map[string]any{
				"dir":     pdir,
				"index":   idxPath,
				"adopted": adopted,
				"skipped": skipped,
			}, time.Since(start).Milliseconds())
			if len(adopted) == 0 && len(skipped) > 0 {
				out.Warnings = append(out.Warnings, "没有任何插件被采纳，见 skipped 的 reason")
			}
			envelope.Emit(out)
			return nil
		},
	}
	c.Flags().StringVar(&dir, "dir", "", "插件目录（默认 ~/.loom/plugins）")
	c.Flags().BoolVar(&all, "all", false, "采纳目录里全部未登记的插件二进制")
	return c
}

// adoptSkip 返回"不能采纳的原因"，空串表示可以采纳。
//
// 三条判据就是 adopt 的全部策略，按"越接近身份、越先判"排列：
//  1. 文件名必须等于 manifest 自述的 kind/driver 推导出的名字——adopt 没有 plugin.yaml
//     可比，这是唯一的身份校验；不做它，一个改名过的二进制就能把 index 的 kind:driver 顶掉。
//  2. sdk_version 必须与宿主一致——否则登记一个跑不起来的插件，index 与实际能力不符。
//  3. 已登记：哈希一致 → 无事可做；哈希不符 → 拒绝，那属于"该重装"（install 会重新对账
//     yaml ↔ manifest，信息量更大），adopt 不静默覆盖别人的登记。
func adoptSkip(base string, m *registry.Manifest, prev *registry.IndexEntry, sum string) string {
	if want := registry.BinaryName(m.Kind, m.Driver); base != want {
		return fmt.Sprintf("文件名与 manifest 不符：应为 %s（manifest 自述 %s:%s）", want, m.Kind, m.Driver)
	}
	if m.SDKVersion != types.SDKVersion {
		return fmt.Sprintf("sdk_version 不兼容：manifest=%q 宿主=%q", m.SDKVersion, types.SDKVersion)
	}
	if prev != nil {
		if prev.SHA256 == sum {
			// 哈希一致但元数据不同 = 版本漂移（ADR-053）：二进制没变，登记表里的
			// version/sdk_version 是旧快照。这正是 adopt 该修的形态（不换文件，只刷新登记）。
			if prev.Version == m.Version && prev.SDKVersion == m.SDKVersion {
				return "已登记且哈希一致"
			}
			return ""
		}
		// 空哈希 = 旧条目/手工放置，从未校验过（06 §3 的校验对它形同虚设）。
		// 这正是 adopt 最有价值的场景：补一个基线，不改版本号之外的任何声明。
		if prev.SHA256 != "" {
			return "已登记但哈希与磁盘不符（用 plugin install 重新安装以刷新登记）"
		}
	}
	return ""
}
