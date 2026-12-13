package cli

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
)

// manifestWorkers 是 `plugin list` 冷缓存时并发握手插件的上限。
// 取值只影响"第一次照面"（缓存空、需要真跑 validate）的墙钟时间：
// 每个插件握手在 Windows 上是一次进程启动 + 一次本地 RPC，串行 11 个约 3–10s，
// 并发到 8 之后基本被单个最慢插件决定。它不改变任何语义。
const manifestWorkers = 8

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
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)

			// 枚举插件目录中的 loom-plugin-* 可执行文件
			plugins := []map[string]any{}
			names := []string{}
			if st, err := os.Stat(env.pluginDir); err == nil && st.IsDir() {
				entries, _ := os.ReadDir(env.pluginDir)
				for _, e := range entries {
					if _, _, ok := parseBinaryName(e.Name()); ok {
						names = append(names, e.Name())
					}
				}
			}
			sort.Strings(names)

			// 并行握手：manifest 走磁盘缓存（registry.ReadManifestCached），缓存命中时
			// 不启动任何插件进程；冷缓存时也只付"最慢那一个"的进程启动，而不是 11 次相加
			// （09 §8.68：`plugin list` 3.4s → 缓存命中命令体 <5ms、冷启动约 1.8s）。
			byIndex := make([]map[string]any, len(names))
			sem := make(chan struct{}, manifestWorkers)
			var wg sync.WaitGroup
			for i, name := range names {
				wg.Add(1)
				go func(i int, name string) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					kind, driver, _ := parseBinaryName(name)
					bin := filepath.Join(env.pluginDir, name)
					m, merr := registry.ReadManifestCached(env.home, bin, []string{})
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
					byIndex[i] = entry
				}(i, name)
			}
			wg.Wait()
			for _, e := range byIndex {
				if e != nil {
					plugins = append(plugins, e)
				}
			}

			// 本命令不读配置也能工作，但"配置文件坏了"不能被静默吞掉（ADR-111 R-4）：
			// 同一台 home 上 status/db 会报 CONFIG_INVALID，这里如果只说 ok，
			// agent 会以为环境没问题。配置读不出就带 warning，判据交给调用方。
			var warnings []string
			if _, cerr := config.Load(env.cfgPath); cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
				warnings = append(warnings, "config not parseable: "+cerr.Error())
			}

			e := envelope.OK("plugin.list", "", "", map[string]any{
				"plugin_dir": env.pluginDir,
				"plugins":    plugins,
			}, time.Since(start).Milliseconds())
			e.Warnings = warnings
			envelope.Emit(e)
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
			m, merr := registry.ReadManifestCached(env.home, bin, []string{})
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
	attachGroupRunE(root)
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
