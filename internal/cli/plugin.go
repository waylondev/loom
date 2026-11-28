package cli

import (
	"os"
	"time"

	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// newPluginCmd: `loom plugin list|show <ref>`（豁免命令，03 §2.3）。
// 列出插件目录中可发现的插件二进制 + 读 manifest。
func newPluginCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "plugin",
		Short: "管理/查看插件",
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "列出可用插件（插件目录 + PATH）",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)

			// 枚举插件目录中的 loom-plugin-* 可执行文件
			plugins := []map[string]any{}
			if st, err := os.Stat(env.pluginDir); err == nil && st.IsDir() {
				entries, _ := os.ReadDir(env.pluginDir)
				for _, e := range entries {
					name := e.Name()
					kind, driver, ok := parseBinaryName(name)
					if !ok {
						continue
					}
					bin := env.pluginDir + "/" + name
					m, merr := registry.ReadManifest(bin, []string{})
					entry := map[string]any{
						"name":   name,
						"kind":   kind,
						"driver": driver,
						"binary": bin,
					}
					if merr != nil {
						entry["manifest_error"] = merr.Error()
					} else {
						entry["version"] = m.Version
						entry["capabilities"] = m.Capabilities
						entry["sdk_version"] = m.SDKVersion
					}
					plugins = append(plugins, entry)
				}
			}

			envelope.Emit(envelope.OK("plugin.list", "", "", map[string]any{
				"plugin_dir": env.pluginDir,
				"plugins":    plugins,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}

	show := &cobra.Command{
		Use:   "show <kind:driver>",
		Short: "读取单插件 manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			ref := args[0]

			// 支持 "db:postgres" 引用或 "db-postgres" 名字
			kind, driver, perr := parseRef(ref)
			if perr != nil {
				if k, d, ok := parseBinaryName(ref); ok {
					kind, driver = k, d
				} else {
					envelope.Emit(envelope.Fail("plugin.show", "BAD_ARGUMENT",
						"invalid plugin ref "+ref, envelope.ExitBadArgs, time.Since(start).Milliseconds()))
					return nil
				}
			}

			bin, ferr := registry.Find(kind, driver, env.pluginDir)
			if ferr != nil {
				envelope.Emit(envelope.Fail("plugin.show", "PLUGIN_UNAVAILABLE",
					ferr.Error(), envelope.ExitPluginUnavailable, time.Since(start).Milliseconds()))
				return nil
			}
			m, merr := registry.ReadManifest(bin, []string{})
			if merr != nil {
				envelope.Emit(envelope.Fail("plugin.show", "PLUGIN_UNAVAILABLE",
					"read manifest failed: "+merr.Error(), envelope.ExitPluginUnavailable,
					time.Since(start).Milliseconds()))
				return nil
			}
			envelope.Emit(envelope.OK("plugin.show."+kind+"-"+driver, "", "", map[string]any{
				"kind":         m.Kind,
				"driver":       m.Driver,
				"version":      m.Version,
				"sdk_version":  m.SDKVersion,
				"capabilities": m.Capabilities,
				"guard":        m.Guard,
				"binary":       bin,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}

	root.AddCommand(list, show)
	return root
}

// parseBinaryName 从 "loom-plugin-<kind>-<driver>.exe" 解析 kind/driver。
func parseBinaryName(name string) (kind, driver string, ok bool) {
	const prefix = "loom-plugin-"
	if len(name) <= len(prefix) {
		return "", "", false
	}
	base := name
	if len(base) > 4 && base[len(base)-4:] == ".exe" {
		base = base[:len(base)-4]
	}
	if len(base) <= len(prefix) || base[:len(prefix)] != prefix {
		return "", "", false
	}
	rest := base[len(prefix):]
	// kind: echo | db | mq | file
	for i := 0; i < len(rest); i++ {
		if rest[i] == '-' {
			k := rest[:i]
			d := rest[i+1:]
			if d == "" || k == "" {
				return "", "", false
			}
			switch k {
			case "echo", "db", "mq", "file":
				return k, d, true
			}
			return "", "", false
		}
	}
	return "", "", false
}
