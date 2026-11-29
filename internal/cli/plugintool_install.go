package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// newPluginInstallCmd: `loom plugin install [--dir ./mydb]`（04 §7）。
//
// 校验 manifest（sdkVersion 匹配、二进制可执行、capabilities 合法）
// → 复制二进制到插件目录 → 计算 SHA-256 登记 index.json。
func newPluginInstallCmd() *cobra.Command {
	var dir string
	c := &cobra.Command{
		Use:   "install [--dir ./mydb]",
		Short: "校验并安装插件（登记 SHA-256 到 index.json）",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			abs := resolveDir(dir)

			p, err := loadPluginYAML(abs)
			if err != nil {
				emitToolFail("plugin.install", "BAD_ARGUMENT",
					"读 plugin.yaml 失败: "+err.Error(), start)
				return nil
			}
			if err := validatePluginYAML(p); err != nil {
				emitToolFail("plugin.install", "BAD_ARGUMENT", err.Error(), start)
				return nil
			}

			binName := registry.BinaryName(p.Kind, p.Driver)
			srcBin := filepath.Join(abs, binName)
			st, err := os.Stat(srcBin)
			if err != nil || st.IsDir() {
				emitToolFail("plugin.install", "BAD_ARGUMENT",
					"二进制未构建: "+srcBin+"（先 loom plugin build --dir "+abs+"）", start)
				return nil
			}

			// 1. 校验运行期 manifest（sdkVersion 匹配 + capabilities 合法）
			m, merr := registry.ReadManifest(srcBin, nil)
			if merr != nil {
				emitToolFail("plugin.install", "PLUGIN_UNAVAILABLE",
					"manifest 校验失败: "+merr.Error(), start)
				return nil
			}
			if m.SDKVersion != types.SDKVersion {
				emitToolFail("plugin.install", "SDK_VERSION_MISMATCH",
					fmt.Sprintf("sdkVersion=%q 但宿主要求 %q", m.SDKVersion, types.SDKVersion), start)
				return nil
			}

			// 2. 复制二进制到插件目录
			if err := os.MkdirAll(env.pluginDir, 0o755); err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}
			dstBin := filepath.Join(env.pluginDir, binName)
			if err := copyFile(srcBin, dstBin, 0o755); err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}

			// 3. 计算 SHA-256 并登记 index.json
			sum, err := registry.SHA256File(dstBin)
			if err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}
			idxPath := filepath.Join(env.home, "index.json")
			idx, err := registry.LoadIndex(idxPath)
			if err != nil {
				emitToolFail("plugin.install", "GENERIC", "读 index.json 失败: "+err.Error(), start)
				return nil
			}
			idx.Plugins[p.Kind+":"+p.Driver] = registry.IndexEntry{
				Kind:        m.Kind,
				Driver:      m.Driver,
				Binary:      binName,
				Version:     m.Version,
				SDKVersion:  m.SDKVersion,
				SHA256:      sum,
				InstalledAt: nowUTCStr(),
			}
			if err := registry.SaveIndex(idxPath, idx); err != nil {
				emitToolFail("plugin.install", "GENERIC", "写 index.json 失败: "+err.Error(), start)
				return nil
			}

			envelope.Emit(envelope.OK("plugin.install", "", "", map[string]any{
				"plugin":      p.Kind + ":" + p.Driver,
				"binary":      dstBin,
				"version":     m.Version,
				"sdk_version": m.SDKVersion,
				"sha256":      sum,
				"index":       idxPath,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	pluginToolFlags(c, &dir)
	return c
}

// newPluginUninstallCmd: `loom plugin uninstall <plugin>`（04 §7）。
//
// 从插件目录与 index.json 移除。
func newPluginUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall <kind:driver|kind-driver>",
		Short: "卸载插件（移除二进制与 index 登记）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			kind, driver, perr := parseRef(args[0])
			if perr != nil {
				emitToolFail("plugin.uninstall", "BAD_ARGUMENT", perr.Error(), start)
				return nil
			}

			binName := registry.BinaryName(kind, driver)
			removed := []string{}

			// 移除二进制
			binPath := filepath.Join(env.pluginDir, binName)
			if _, err := os.Stat(binPath); err == nil {
				if rerr := os.Remove(binPath); rerr != nil {
					emitToolFail("plugin.uninstall", "GENERIC", rerr.Error(), start)
					return nil
				}
				removed = append(removed, binPath)
			}

			// 移除 index 登记
			idxPath := filepath.Join(env.home, "index.json")
			idx, err := registry.LoadIndex(idxPath)
			if err == nil {
				if _, ok := idx.Plugins[kind+":"+driver]; ok {
					delete(idx.Plugins, kind+":"+driver)
					_ = registry.SaveIndex(idxPath, idx)
					removed = append(removed, idxPath)
				}
			}

			envelope.Emit(envelope.OK("plugin.uninstall", "", "", map[string]any{
				"plugin":  kind + ":" + driver,
				"removed": removed,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// copyFile 复制文件并设权限。
func copyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, mode)
}

// nowUTCStr 返回 RFC3339 UTC 时间戳（与 registry 内部一致）。
func nowUTCStr() string { return time.Now().UTC().Format(time.RFC3339) }
