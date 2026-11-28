package cli

import (
	"time"

	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// newSchemaCmd: `loom schema [service] [plugin <plugin>]`（03 §4.1 权威）。
// 无参 → 全部能力 schema；schema <service> → 单个服务；schema plugin <plugin> → 单插件。
// TypeError: 无 instance 时省略 policy/writable（03 §4.1）。
func newSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "schema [service|plugin <plugin>]",
		Short: "输出能力自省 schema",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)

			// schema plugin <plugin>
			if len(args) >= 2 && args[0] == "plugin" {
				pluginRef := args[1]
				out, ok := pluginSchema(env, pluginRef)
				if !ok {
					envelope.Emit(envelope.Fail("schema", "PLUGIN_UNAVAILABLE",
						"plugin not readable: "+pluginRef, envelope.ExitPluginUnavailable,
						time.Since(start).Milliseconds()))
					return nil
				}
				envelope.Emit(envelope.OK("schema.plugin."+pluginRef, "", "", out,
					time.Since(start).Milliseconds()))
				return nil
			}

			// 读取配置（无 config 也返回空服务视图）
			cfg, err := config.Load(env.cfgPath)
			if err != nil {
				envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
					"load config failed: "+err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}

			// 收集全部能力 → 服务视图
			services := serviceCatalog(cfg, env)

			// schema <service> 分支
			if len(args) == 1 {
				svc := args[0]
				v, ok := services[svc]
				if !ok {
					envelope.Emit(envelope.Fail("schema."+svc, "SERVICE_NOT_AVAILABLE",
						"unknown service "+svc, envelope.ExitPluginUnavailable,
						time.Since(start).Milliseconds()))
					return nil
				}
				envelope.Emit(envelope.OK("schema."+svc, "", "", v,
					time.Since(start).Milliseconds()))
				return nil
			}

			// 无参：全部
			envelope.Emit(envelope.OK("schema", "", "", map[string]any{
				"services": services,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// serviceCatalog 汇总配置中实例声明的能力（不启动插件；纯配置+manifest 静态信息）。
func serviceCatalog(cfg *config.File, env env) map[string]any {
	// 尝试读 manifest（失败则以 kind-driver 推断能力集）
	manifestCaps := map[string][]string{} // instanceID -> caps
	binOf := map[string]string{}          // instanceID -> bin
	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		if perr != nil {
			continue
		}
		bin, ferr := registry.Find(kind, driver, env.pluginDir)
		if ferr != nil {
			binOf[inst.ID] = ""
			continue
		}
		binOf[inst.ID] = bin
		caps := inferCaps(kind, driver)
		if m, merr := registry.ReadManifest(bin, []string{}); merr == nil {
			caps = m.Capabilities
		}
		manifestCaps[inst.ID] = caps
	}
	_ = binOf

	// 按能力名聚合 instance 列表（无 instance 时省略 policy/writable）
	capInstances := map[string][]map[string]any{}
	for _, inst := range cfg.Instances {
		for _, c := range manifestCaps[inst.ID] {
			capInstances[c] = append(capInstances[c], map[string]any{
				"id":     inst.ID,
				"plugin": inst.Plugin,
			})
		}
	}

	svc := map[string]any{}
	for name, insts := range capInstances {
		svc[name] = map[string]any{
			"capability": name,
			"instances":  insts,
			// 无 instance 的 schema：省略 policy/writable（03 §4.1）
		}
	}
	return svc
}

// inferCaps 按 kind/driver 推断默认能力集（读取 manifest 失败时的兜底；echo 特殊）。
func inferCaps(kind, driver string) []string {
	// 读 manifest 优先已并入 serviceCatalog；此处静态兜底
	switch kind {
	case "db":
		return []string{"db.query", "db.schema", "db.write"}
	case "mq":
		return []string{"mq.consume", "mq.publish"}
	case "file":
		return []string{"file.list", "file.open", "file.write", "file.delete"}
	case "echo":
		return []string{"echo.echo"}
	}
	_ = driver
	return nil
}

// pluginSchema 读单插件 manifest（schema plugin <plugin>）。
func pluginSchema(env env, pluginRef string) (map[string]any, bool) {
	kind, driver, err := parseRef(pluginRef)
	if err != nil {
		return nil, false
	}
	bin, err := registry.Find(kind, driver, env.pluginDir)
	if err != nil {
		return nil, false
	}
	m, err := registry.ReadManifest(bin, []string{})
	if err != nil {
		return nil, false
	}
	return map[string]any{
		"kind":         m.Kind,
		"driver":       m.Driver,
		"version":      m.Version,
		"sdk_version":  m.SDKVersion,
		"capabilities": m.Capabilities,
		"guard":        m.Guard,
	}, true
}