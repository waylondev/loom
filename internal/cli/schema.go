package cli

import (
	"encoding/json"
	"time"

	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// newSchemaCmd: `loom schema [service] [plugin <plugin>]`（03 §4.1 权威）。
// 无参 → 全部能力 schema；schema <service> → 单个服务；schema plugin <plugin> → 单插件。
// 输出为纯配置+manifest 视图，不含任何授权字段（ADR-027）。
func newSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "schema [capability|plugin <plugin>]",
		Short: "输出能力自省 schema（capability 形如 db.query；插件级用 plugin <ref>）",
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
					err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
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
						"unknown capability "+svc, envelope.ExitPluginUnavailable,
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

// capSchema 是能力的入参+出参 schema 信息（来自插件 manifest，ADR-016/ADR-041）。
type capSchema struct {
	props  map[string]any  // 入参 draft-07 properties（config_schemas）
	req    []string        // 入参 required 数组
	output json.RawMessage // 出参 schema（output_schemas，可空）
}

// serviceCatalog 汇总配置中实例声明的能力（不启动插件进程；纯配置+manifest 静态信息）。
// 输出 draft-07 合成 schema（03 §4.2）。
//
// ADR-041（元驱动）：能力签名完全自述——入参来自 config_schemas，出参来自
// output_schemas。不再有「宿主按 kind 推断能力集」的兜底（旧 inferCaps 删除）：
// 插件未安装/读不到 manifest → 该能力不进入 schema（03 §4.3 自省必须真实，
// 不虚构不存在的服务）。
func serviceCatalog(cfg *config.File, env env) map[string]any {
	manifestCaps := map[string][]string{} // instanceID -> caps
	capSchemas := map[string]capSchema{}  // capability -> 入参+出参 schema（首个声明者）
	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		if perr != nil {
			continue
		}
		bin, ferr := registry.Find(kind, driver, env.pluginDir)
		if ferr != nil {
			continue // 插件未安装：能力不进入 schema（自省必须真实）
		}
		m, merr := registry.ReadManifest(bin, []string{})
		if merr != nil {
			continue
		}
		manifestCaps[inst.ID] = m.Capabilities
		for _, c := range m.Capabilities {
			if _, seen := capSchemas[c]; seen {
				continue // 同能力多插件：取首个声明者
			}
			cs := capSchema{}
			if raw, ok := m.ConfigSchemas[c]; ok {
				var sch map[string]any
				if err := json.Unmarshal(raw, &sch); err == nil {
					cs.props, _ = sch["properties"].(map[string]any)
					if r, ok := sch["required"].([]any); ok {
						for _, rr := range r {
							if s, ok := rr.(string); ok {
								cs.req = append(cs.req, s)
							}
						}
					}
				}
			}
			if raw, ok := m.OutputSchemas[c]; ok {
				cs.output = raw
			}
			capSchemas[c] = cs
		}
	}

	// 按能力名聚合 instance 列表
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
		svc[name] = serviceSchema(name, insts, capSchemas[name])
	}
	return svc
}

// serviceSchema 构造单个服务的 draft-07 schema（03 §4.2 权威）。
// properties 来自 config_schemas；output 来自 output_schemas（插件自述，ADR-041）。
func serviceSchema(name string, insts []map[string]any, ci capSchema) map[string]any {
	sch := map[string]any{
		"$schema":    "http://json-schema.org/draft-07/schema#",
		"title":      name,
		"type":       "object",
		"capability": name,
	}
	props := ci.props
	if props == nil {
		props = map[string]any{}
	}
	if len(props) > 0 {
		sch["properties"] = props
	}
	if len(ci.req) > 0 {
		sch["required"] = ci.req
	}
	// output：插件自述（ADR-041）。缺省 → 省略 output（仍合法 draft-07）。
	if len(ci.output) > 0 {
		var out map[string]any
		if err := json.Unmarshal(ci.output, &out); err == nil {
			sch["output"] = out
		}
	}
	// 不输出任何授权字段——能否写得看目标系统账号权限，宿主无从得知也不猜（ADR-027）。
	sch["instances"] = insts
	return sch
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
		"kind":           m.Kind,
		"driver":         m.Driver,
		"version":        m.Version,
		"sdk_version":    m.SDKVersion,
		"capabilities":   m.Capabilities,
		"config_schemas": m.ConfigSchemas,
		"output_schemas": m.OutputSchemas,
	}, true
}
