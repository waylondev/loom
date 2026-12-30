package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
)

// newSchemaCmd: `loom schema [service] [plugin <plugin>]`（03 §4.1 权威）。
// 无参 → 全部能力 schema；schema <service> → 单个服务；schema plugin <plugin> → 单插件。
// 输出为纯配置+manifest 视图，不含任何授权字段（ADR-027）。
func newSchemaCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "schema [capability]",
		Short: "输出能力自省 schema（capability 形如 db.query；插件级用 plugin <ref>）",
		// 位置参数最多两个（`plugin <ref>` 形态）；多给的词此前被静默忽略（ADR-110 D-15）。
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)

			// --capability 是位置参数的等价写法（03 §4.1）：agent 常按"flag 才叫参数"的
			// 直觉写 `schema --capability db.query`，此前会拿到空视图——能查到却查不到，
			// 是自省面上最贵的一种失败。两种写法同义，同时给则明确报错，不猜。
			filter, _ := cmd.Flags().GetString("filter")
			limit, _ := cmd.Flags().GetInt("limit")
			// 空值与负数是"写了但没写对"：`--filter ""` 会被读成全量、`--limit -1` 会被读成不截断，
			// 两种都让调用方以为自己在过滤（ADR-140 fail-closed，不静默改语义）。
			if cmd.Flags().Changed("filter") && filter == "" {
				envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
					"--filter 需要一个非空子串；看全量索引请不要带 --filter",
					envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			if limit < 0 {
				envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
					fmt.Sprintf("--limit 不能为负（收到 %d）；0 表示全列，正数表示最多列几条", limit),
					envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			if cmd.Flags().Changed("limit") && filter == "" {
				envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
					"--limit 只与 --filter 同用（无过滤的索引视图就是全量）",
					envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			if filter != "" && (len(args) > 0 || capFlagOf(cmd) != "") {
				// 过滤是"看索引"的动作，单能力查询已是精确视图：两者同给说明调用方在猜，
				// 猜的结果（被过滤掉的精确查询）比报错更难查。
				envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
					"--filter 只用于无参数的索引视图；查单个能力请直接给能力名（两者同给无法判断你要哪一个）",
					envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}

			capFlag, _ := cmd.Flags().GetString("capability")
			if capFlag != "" {
				if len(args) > 0 {
					envelope.Emit(envelope.Fail("schema", "BAD_ARGUMENT",
						"--capability 与位置参数只能给一个（两者同义）", envelope.ExitBadArgs,
						time.Since(start).Milliseconds()))
					return nil
				}
				args = []string{capFlag}
			}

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
				envelope.Emit(envelope.Fail("schema", "CONFIG_INVALID",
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
					// 两种"查不到"必须分开（ADR-110 D-16）：
					//   - 能力名在命令树里存在，但没有实例/插件声明它 → 服务不可用（装插件/配实例）
					//   - 能力名根本不在命令树里 → 调用方写错了（改名字；给候选清单）
					// 此前一律报 SERVICE_NOT_AVAILABLE/4，agent 会去查环境而不是改调用。
					if isKnownCapability(cmd, env, svc) {
						envelope.Emit(envelope.Fail("schema."+svc, "SERVICE_NOT_AVAILABLE",
							"capability not declared by any configured instance: "+svc,
							envelope.ExitPluginUnavailable, time.Since(start).Milliseconds()))
						return nil
					}
					names := make([]string, 0, len(services))
					for name := range services {
						names = append(names, name)
					}
					sort.Strings(names)
					e := envelope.Fail("schema."+svc, "BAD_ARGUMENT",
						fmt.Sprintf("unknown capability %q（可用能力见 expected.commands）", svc),
						envelope.ExitBadArgs, time.Since(start).Milliseconds())
					hint := fmt.Sprintf("%s 不是本机已配置的能力；可用能力见 expected.commands", svc)
					var expected map[string]any
					var tail string
					expected, tail, _ = withCommandList(map[string]any{"given": svc}, names, "")
					hint += tail
					if best, ok := nearestMatch(svc, names); ok {
						hint = fmt.Sprintf("%s 不是本机已配置的能力；最接近的是 %s", svc, best)
						expected["command"] = best
					}
					if len(names) == 0 {
						hint = fmt.Sprintf("%s 不是本机已配置的能力；当前没有可用能力（先装插件、再配实例）", svc)
					}
					envelope.Emit(e.WithHint(hint, expected))
					return nil
				}
				envelope.Emit(envelope.OK("schema."+svc, "", "", v,
					time.Since(start).Milliseconds()))
				return nil
			}

			// 无参：全部（可带 --filter 做索引过滤，ADR-140）
			if filter != "" {
				view, n := filterServices(services, filter, limit)
				out := map[string]any{
					"filter":             filter,
					"services":           view,
					"matched_total":      n,
					"capabilities_total": len(services),
					"truncated":          n > len(view),
				}
				ms := time.Since(start).Milliseconds()
				if n == 0 {
					e := envelope.OK("schema", "", "", out, ms)
					e.Warnings = append(e.Warnings, fmt.Sprintf(
						"没有能力名或说明包含 %q（本机共 %d 个能力；不带 --filter 看全量）", filter, len(services)))
					envelope.Emit(e)
					return nil
				}
				envelope.Emit(envelope.OK("schema", "", "", out, ms))
				return nil
			}
			envelope.Emit(envelope.OK("schema", "", "", map[string]any{
				"services": services,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	c.Flags().String("capability", "", "要查询的能力名（如 db.query；等价于位置参数）")
	c.Flags().String("filter", "", "只在索引视图里保留能力名或说明**包含**该子串的能力（不区分大小写）")
	c.Flags().Int("limit", 40, "--filter 时最多列几条（0=全列；截断会在 truncated 里自述）")
	return c
}

// isKnownCapability 判定能力名是否**真实存在**，用于区分"服务不可用"与"名字写错"。
//
// 两个来源，任一成立即算存在：
//  1. 命令树里有节点（形如 db.query → `loom db query`）：树是能力名的唯一投影
//     （ADR-041/096），有节点但没有任何实例声明它 → 服务不可用；
//  2. 命令树里没有节点，但配置声明了这个 kind 的实例、且该 kind 的插件**全部**
//     不可用（没装/二进制缺）——节点之所以缺失是插件缺，不是名字错。
//
// 两个都不成立才是"调用方写错"（BAD_ARGUMENT + 候选清单）。要求能力名至少两级
// （kind.capability），否则 `schema db` 会被当成"能力存在但不可用"。
func isKnownCapability(cmd *cobra.Command, e env, svc string) bool {
	parts := strings.Split(svc, ".")
	if len(parts) < 2 {
		return false
	}
	if c, _, err := cmd.Root().Find(parts); err == nil && c != nil {
		if c.Parent() != nil && c.Parent().Parent() != nil {
			return true
		}
	}
	kind := parts[0]
	cfg, err := config.Load(e.cfgPath)
	if err != nil || cfg == nil {
		return false
	}
	drivers := map[string]bool{}
	for _, inst := range cfg.Instances {
		k, d, perr := parseRef(inst.Plugin)
		if perr == nil && k == kind {
			drivers[d] = true
		}
	}
	if len(drivers) == 0 {
		return false
	}
	for d := range drivers {
		if _, ferr := registry.Find(kind, d, e.pluginDir); ferr == nil {
			// 插件在，节点本该生成——名字仍然对不上，就是写错了。
			return false
		}
	}
	return true
}

// capSchema 是能力的入参+出参 schema 信息（来自插件 manifest，ADR-016/ADR-041），
// 加上 ADR-046 补齐的声明面：来源插件、审计分类、声明式边界。
type capSchema struct {
	props      map[string]any  // 入参 draft-07 properties（config_schemas）
	req        []string        // 入参 required 数组
	output     json.RawMessage // 出参 schema（output_schemas，可空）
	plugin     string          // 该能力的来源插件 ref（kind:driver）
	auditClass string          // read|write：审计分类，不是权限（ADR-043/046）
	boundaries []*registry.Boundary
}

// parseParamSchema 拆 config_schemas 的 properties / required。
//
// 一处解析两处用（buildCatalog 生成命令树、serviceCatalog 生成自省视图）——
// 同一份声明解读只出现一次。
func parseParamSchema(raw json.RawMessage) (props map[string]any, required []string) {
	var sch map[string]any
	if err := json.Unmarshal(raw, &sch); err != nil {
		return nil, nil
	}
	props, _ = sch["properties"].(map[string]any)
	if r, ok := sch["required"].([]any); ok {
		for _, rr := range r {
			if s, ok := rr.(string); ok {
				required = append(required, s)
			}
		}
	}
	return props, required
}

// auditClassOf 把写能力声明翻译成审计分类（ADR-043）：插件声明显式优先，
// 未声明时回退能力名后缀启发式（兼容旧插件）。
//
// 这是**审计可观测性**分类，不是权限判定——能不能写由目标系统决定（ADR-027）。
func auditClassOf(m *registry.Manifest, capName string) string {
	if len(m.WriteCapabilities) > 0 {
		if hasCapStr(m.WriteCapabilities, capName) {
			return "write"
		}
		return "read"
	}
	if isWriteCapability(capName) {
		return "write"
	}
	return "read"
}

// boundariesOf 取该能力适用的边界声明（capability 留空 = 全 kind）。
func boundariesOf(m *registry.Manifest, capName string) []registry.Boundary {
	var out []registry.Boundary
	for _, b := range m.Boundaries {
		if b.Capability == "" || b.Capability == capName {
			out = append(out, b)
		}
	}
	return out
}

// serviceCatalog 汇总配置中实例声明的能力（不启动插件进程；纯配置+manifest 静态信息）。
// 输出 draft-07 合成 schema（03 §4.2）。
//
// ADR-041（元驱动）：能力签名完全自述——入参来自 config_schemas，出参来自
// output_schemas。不再有「宿主按 kind 推断能力集」的兜底（旧 inferCaps 删除）：
// 插件未安装/读不到 manifest → 该能力不进入 schema（03 §4.3 自省必须真实，
// 不虚构不存在的服务）。
//
// ADR-046：**直接复用 buildCatalog**，而不是再扫一遍 config+manifest。命令树与
// 自省视图本来就该是同一份目录的两种投影——两个扫描器各自维护，就是两处漂移源
// （内建兜底能力出现在命令树里、却不在 schema 里，即先前的真实症状）。
func serviceCatalog(cfg *config.File, env env) map[string]any {
	cat := buildCatalog(cfg, env)
	if cat.err != nil {
		// 自省视图与命令树同源：声明面自相矛盾时，把"缺了什么"如实说出来，
		// 而不是给出一份看起来完整、实际少了能力的目录（ADR-126）。
		fmt.Fprintf(os.Stderr, "schema: %v\n", cat.err)
	}
	svc := map[string]any{}
	for _, kind := range cat.kinds {
		for name, spec := range cat.specs[kind] {
			svc[name] = serviceSchema(name, cat.capInstances[name], spec)
		}
	}
	return svc
}

// capSchema 把 capabilitySpec 转成自省视图需要的形状（ADR-046）。
func (spec *capabilitySpec) capSchema() capSchema {
	class := "read"
	if spec.isWrite() {
		class = "write"
	}
	return capSchema{
		props:      spec.props,
		req:        spec.required,
		output:     spec.output,
		plugin:     spec.plugin,
		auditClass: class,
		boundaries: spec.boundaries,
	}
}

// serviceSchema 构造单个服务的 draft-07 schema（03 §4.2 权威）。
// properties 来自 config_schemas；output 来自 output_schemas（插件自述，ADR-041）。
//
// 同能力被多个插件声明时（03 §4.1 的"能力来源插件"只够描述单插件）：
//   - 顶层字段描述**确定性 primary**（插件引用字典序最小，03 §5.2）；
//   - `plugins` 数组给出**逐插件精确声明**——两个插件的入参/出参可以不同
//     （实测 mq publish：kafka 无 retain，mqtt 有），只给一份就会误导调用方，
//     也让运行期对账用错 schema（假 warnings）。
func serviceSchema(name string, insts []map[string]any, spec *capabilitySpec) map[string]any {
	ci := spec.capSchema()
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
	// 展示元数据（ADR-136）：自省视图是 agent 的**目录**，废弃标注必须在这里也出现，
	// 否则"用 --help 能看到、用 loom schema 看不到"会让程序化选能力的一侧漏掉这条事实。
	if spec.desc != "" {
		sch["description"] = spec.desc
	}
	if spec.deprecated {
		sch["deprecated"] = true
	}
	// output：插件自述（ADR-041）。缺省 → 省略 output（仍合法 draft-07）。
	if len(ci.output) > 0 {
		var out map[string]any
		if err := json.Unmarshal(ci.output, &out); err == nil {
			sch["output"] = out
		}
	}
	// 不输出任何授权字段——能否写得看目标系统账号权限，宿主无从得知也不猜（ADR-027）。
	//
	// 但**审计分类**与**声明式边界**是 agent 需要知道的事实（ADR-046）：前者决定
	// 这次调用会不会进 write 审计，后者决定路径参数必须在哪个 root 内。两者都不是
	// 授权判定，故不以 readonly/writable 命名，字段名叫 audit_class / boundaries。
	sch["audit_class"] = ci.auditClass
	switch {
	case ci.plugin != "":
		sch["plugin"] = ci.plugin
	default:
		// 宿主兜底声明（插件未安装也生成命令，ADR-020 L2）没有来源插件。
		// 字段不能缺：agent 用 plugin 回答"这个能力要装哪个插件"，缺字段会被读成
		// "不需要插件"，与事实相反。标成 <kind>:builtin 并显式 builtin=true。
		sch["plugin"] = spec.kind + ":builtin"
		sch["builtin"] = true
	}
	if list := boundaryList(ci.boundaries); len(list) > 0 {
		sch["boundaries"] = list
	}
	if len(spec.siblings) > 1 {
		sch["plugins"] = variantSchemas(spec)
	}
	sch["instances"] = insts
	return sch
}

// variantSchemas 输出逐插件声明（按插件引用字典序，确定有序）。
func variantSchemas(spec *capabilitySpec) []map[string]any {
	refs := make([]string, 0, len(spec.siblings))
	for ref := range spec.siblings {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	out := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		sub := spec.siblings[ref]
		ci := sub.capSchema()
		v := map[string]any{"plugin": ci.plugin, "audit_class": ci.auditClass}
		if len(ci.props) > 0 {
			v["properties"] = ci.props
		}
		if len(ci.req) > 0 {
			v["required"] = ci.req
		}
		if len(ci.output) > 0 {
			var o map[string]any
			if err := json.Unmarshal(ci.output, &o); err == nil {
				v["output"] = o
			}
		}
		if list := boundaryList(ci.boundaries); len(list) > 0 {
			v["boundaries"] = list
		}
		out = append(out, v)
	}
	return out
}

// boundaryList 把边界声明渲染成自省字段（不属于授权，见 ADR-046）。
func boundaryList(bs []*registry.Boundary) []map[string]any {
	list := make([]map[string]any, 0, len(bs))
	for _, b := range bs {
		item := map[string]any{"param": b.Param, "source": b.Source}
		if b.Capability != "" {
			item["capability"] = b.Capability
		}
		list = append(list, item)
	}
	return list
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
		"kind":               m.Kind,
		"driver":             m.Driver,
		"version":            m.Version,
		"sdk_version":        m.SDKVersion,
		"capabilities":       m.Capabilities,
		"config_schemas":     m.ConfigSchemas,
		"output_schemas":     m.OutputSchemas,
		"write_capabilities": m.WriteCapabilities,
		"boundaries":         m.Boundaries,
	}, true
}

// capFlagOf 读 --capability（供 --filter 的互斥判断用；pending 值已由 cobra 解析）。
func capFlagOf(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("capability")
	return v
}

// filterServices 在索引视图里按子串过滤（能力名 或 说明，不区分大小写）。
//
// 为什么是子串而不是"按 tag 分组"（docs/13 §5 第 2 条）：命令面是能力的 1:1 投影，
// 分组会要求 agent 先猜业务方怎么分组；而它的真实动作是**查**——"有没有跟附件相关的接口"。
// 子串匹配可预测、可解释，也不需要宿主理解业务分类（它不认识 OpenAPI 的 tag 语义）。
// 排序沿用索引的字典序，截断按 --limit，且 matched_total 永远给全量匹配数。
func filterServices(services map[string]any, filter string, limit int) (map[string]any, int) {
	needle := strings.ToLower(filter)
	names := make([]string, 0, len(services))
	for name, raw := range services {
		if strings.Contains(strings.ToLower(name), needle) || serviceDescContains(raw, needle) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	total := len(names)
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	view := make(map[string]any, len(names))
	for _, name := range names {
		view[name] = services[name]
	}
	return view, total
}

// serviceDescContains 在能力的 description 里找子串（ADR-136 起 spec 的 summary 会出现在这里）。
func serviceDescContains(raw any, needle string) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	d, _ := m["description"].(string)
	return d != "" && strings.Contains(strings.ToLower(d), needle)
}
