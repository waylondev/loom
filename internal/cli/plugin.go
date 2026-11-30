package cli

import (
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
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
					merr.Error(), envelope.ExitPluginUnavailable,
					time.Since(start).Milliseconds()))
				return nil
			}
			res := map[string]any{
				"kind":         m.Kind,
				"driver":       m.Driver,
				"version":      m.Version,
				"sdk_version":  m.SDKVersion,
				"capabilities": m.Capabilities,
				"binary":       bin,
			}
			// ADR-043：声明也必须可自省——agent 要能看见写路径与边界。
			if len(m.WriteCapabilities) > 0 {
				res["write_capabilities"] = m.WriteCapabilities
			}
			if len(m.Boundaries) > 0 {
				res["boundaries"] = m.Boundaries
			}
			if len(m.OutputSchemas) > 0 {
				res["output_schemas"] = m.OutputSchemas
			}
			envelope.Emit(envelope.OK("plugin.show."+kind+"-"+driver, "", "", res,
				time.Since(start).Milliseconds()))
			return nil
		},
	}

	root.AddCommand(list, show)
	addPluginTools(root)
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
	// kind 由插件自述（ADR-041/ADR-043）：不枚举白名单，只校验段名格式。
	// "loom-plugin-<kind>-<driver>.exe" 在第一个 '-' 处切开。
	for i := 0; i < len(rest); i++ {
		if rest[i] == '-' {
			k := rest[:i]
			d := rest[i+1:]
			if !config.ValidKind(k) || !registry.ValidDriver(d) {
				return "", "", false
			}
			return k, d, true
		}
	}
	return "", "", false
}
