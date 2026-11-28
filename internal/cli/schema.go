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
// 无 instance 指定时省略 policy/writable（03 §4.1）。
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

// capInfo 是能力的入参 schema 信息（来自插件 manifest config_schemas，ADR-016）。
type capInfo struct {
	props map[string]any // 入参 draft-07 properties
	req   []string       // required 数组
}

// serviceCatalog 汇总配置中实例声明的能力（不启动插件；纯配置+manifest 静态信息）。
// 输出 draft-07 合成 schema（03 §4.2）：无 instance 时省略 policy/writable。
func serviceCatalog(cfg *config.File, env env) map[string]any {
	// 尝试读 manifest（失败则以 kind-driver 推断能力集）
	manifestCaps := map[string][]string{} // instanceID -> caps
	capSchemas := map[string]capInfo{}    // capability -> 入参 schema 信息（首个声明者）
	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		if perr != nil {
			continue
		}
		bin, ferr := registry.Find(kind, driver, env.pluginDir)
		// 二进制缺失不跳过：schema 是"配置声明视图"（03 §4.1），
		// 用 inferCaps 兜底能力集；manifest 只是把 properties 补全（ADR-016）。
		caps := inferCaps(kind, driver)
		var schemas map[string]json.RawMessage
		if ferr == nil {
			if m, merr := registry.ReadManifest(bin, []string{}); merr == nil {
				caps = m.Capabilities
				schemas = m.ConfigSchemas
			}
		}
		manifestCaps[inst.ID] = caps
		// 取首个声明者的 config_schemas（同能力多插件：以第一个出现者为准）
		for _, c := range caps {
			if _, seen := capSchemas[c]; seen {
				continue
			}
			raw, ok := schemas[c]
			if !ok {
				continue
			}
			var sch map[string]any
			if err := json.Unmarshal(raw, &sch); err != nil {
				continue
			}
			props, _ := sch["properties"].(map[string]any)
			req := []string{}
			if r, ok := sch["required"].([]any); ok {
				for _, rr := range r {
					if s, ok := rr.(string); ok {
						req = append(req, s)
					}
				}
			}
			capSchemas[c] = capInfo{props: props, req: req}
		}
	}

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
		svc[name] = serviceSchema(name, insts, capSchemas[name])
	}
	return svc
}

// serviceSchema 构造单个服务的 draft-07 schema（03 §4.2 权威）。
// properties 来自插件 config_schemas（ADR-016）；output 由宿主按能力合成；
// 无 instance 时省略 policy/writable（03 §4.1）。
func serviceSchema(name string, insts []map[string]any, ci capInfo) map[string]any {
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
	// output：宿主按能力合成（03 §4.2：对应信封 result 结构，由 SDK 类型推导）
	if out := outputSchema(name); out != nil {
		sch["output"] = out
	}
	// readonly：由能力名推断（写能力 false，其余 true）
	sch["readonly"] = !isWriteCapability(name)
	sch["instances"] = insts
	// 不携带 instance → 省略 policy/writable（03 §4.1）
	return sch
}

// isWriteCapability 判断能力是否为写能力（宿主命令面写语义；04 §4 只读/写拆分）。
func isWriteCapability(name string) bool {
	switch name {
	case "db.write", "mq.publish", "file.write", "file.delete":
		return true
	}
	return false
}

// outputSchema 合成能力返回结构（信封 result 字段；03 §4.2）。
// 新能力（ADR-014 注册表驱动装配前）退回 nil → schema 省略 output。
func outputSchema(name string) map[string]any {
	switch name {
	case "db.query":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"columns":   map[string]any{"type": "array"},
				"rows":      map[string]any{"type": "array"},
				"row_count": map[string]any{"type": "integer"},
			},
		}
	case "db.write":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"affected": map[string]any{"type": "integer"},
			},
		}
	case "db.schema":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tables": map[string]any{"type": "array"},
			},
		}
	case "echo.echo":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{"type": "string"},
			},
		}
	case "mq.consume":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"messages": map[string]any{"type": "array"},
			},
		}
	case "mq.publish":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"partition": map[string]any{"type": "integer"},
				"offset":    map[string]any{"type": "integer"},
			},
		}
	case "file.list":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"entries": map[string]any{"type": "array"},
			},
		}
	case "file.open":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"data": map[string]any{"type": "string"},
			},
		}
	case "file.write", "file.delete":
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ok": map[string]any{"type": "boolean"},
			},
		}
	}
	return nil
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
		"kind":           m.Kind,
		"driver":         m.Driver,
		"version":        m.Version,
		"sdk_version":    m.SDKVersion,
		"capabilities":   m.Capabilities,
		"config_schemas": m.ConfigSchemas,
		"guard":          m.Guard,
	}, true
}
