// 动态命令树生成器（ADR-041 元驱动能力模型的核心落点）。
//
// 旧模型（root.go 硬编码 newDBCmd/newMQCmd/newFileCmd/newCacheCmd）把命令树静态
// 枚举为 db/mq/file/cache，每加一个能力或 kind 都要改宿主。元驱动下，命令树从
// **config 实例 + 插件 manifest** 动态生成：
//
//   - 扫描 config 的每个 instance，读其插件的 manifest；
//   - 按 kind 聚合能力，生成 `loom <kind> <capability>` 命令；
//   - 子命令名 = 能力名去掉 `<kind>.` 前缀（db.query → `loom db query`）；
//   - flag 从入参 schema（config_schemas）的 properties 推导（type → flag 类型）；
//   - 执行时收集 flag → params map，走 session.runInvoke（通用 Invoke）。
//
// 新增能力/kind：只需插件在 manifest 声明，宿主命令树自动出现——零宿主改动。
//
// **协议级边界保留**：file 能力的 pathroot 越界判定（PATH_VIOLATION）是宿主
// 声明式安全边界（依赖 config 的 root 字段，宿主拥有），不随能力语义下沉到插件。
package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/loom-cli/loom/internal/audit"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/pathroot"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// capabilitySpec 是一个能力的完整自述（供命令生成与 schema 自省共用）。
type capabilitySpec struct {
	capability string          // 能力名（如 db.query）
	name       string          // 子命令名（如 query）
	kind       string          // 能力所属 kind（如 db）
	props      map[string]any  // 入参 draft-07 properties（来自 config_schemas）
	required   []string        // 入参 required 键
	output     json.RawMessage // 出参 schema（来自 output_schemas，可空）
}

// catalog 是「配置实例 + manifest」扫描出的能力目录。
type catalog struct {
	// kind → 能力名 → spec（同一能力多插件声明时取首个）
	specs map[string]map[string]*capabilitySpec
	// kind 列表（稳定排序，供命令树生成顺序确定）
	kinds []string
}

// buildCatalog 扫描 config 全部实例，读各自插件的 manifest，聚合能力目录。
//
// 不启动插件进程（只执行 `validate` 读 manifest）。
//
// **协议边界兜底（ADR-020 L2 先于 L3）**：file 是唯一由宿主持有协议级安全边界
// 的 kind（pathroot 越界判定，宿主拥有 config.root）。因此即便 file 插件未安装，
// 宿主也必须生成 file 的能力命令——让 L2 边界校验（PATH_VIOLATION）先于
// L3 插件定位（PLUGIN_UNAVAILABLE）产生。其余 kind（db/mq/cache…）无宿主边界，
// 插件未安装则能力不进命令树，调用时由 session.bind 给出 PLUGIN_UNAVAILABLE。
func buildCatalog(cfg *config.File, env env) *catalog {
	c := &catalog{specs: map[string]map[string]*capabilitySpec{}}
	seenKind := map[string]bool{}

	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		if perr != nil {
			continue
		}
		bin, ferr := registry.Find(kind, driver, env.pluginDir)
		if ferr != nil {
			// 插件未安装：仅 file 类保留协议边界兜底，其余跳过。
			if _, ok := c.specs[kind]; !ok {
				c.specs[kind] = map[string]*capabilitySpec{}
			}
			mergeFallbackSpecs(c, kind, seenKind)
			continue
		}
		m, merr := registry.ReadManifest(bin, []string{})
		if merr != nil {
			mergeFallbackSpecs(c, kind, seenKind)
			continue
		}
		if _, ok := c.specs[kind]; !ok {
			c.specs[kind] = map[string]*capabilitySpec{}
		}
		for _, capName := range m.Capabilities {
			if _, exists := c.specs[kind][capName]; exists {
				continue // 同能力多插件：取首个声明者
			}
			name := capName
			if len(name) > len(kind)+1 && name[:len(kind)+1] == kind+"." {
				name = name[len(kind)+1:]
			}
			spec := &capabilitySpec{capability: capName, name: name, kind: kind}
			if raw, ok := m.ConfigSchemas[capName]; ok {
				var sch map[string]any
				if err := json.Unmarshal(raw, &sch); err == nil {
					spec.props, _ = sch["properties"].(map[string]any)
					if r, ok := sch["required"].([]any); ok {
						for _, rr := range r {
							if s, ok := rr.(string); ok {
								spec.required = append(spec.required, s)
							}
						}
					}
				}
			}
			if raw, ok := m.OutputSchemas[capName]; ok {
				spec.output = raw
			}
			c.specs[kind][capName] = spec
		}
		if !seenKind[kind] {
			seenKind[kind] = true
			c.kinds = append(c.kinds, kind)
		}
	}
	// 遍历结束后无条件补齐 file 兜底：catalog 是按 config 的 instance 驱动的，
	// 若配置里没有任何 file 实例，循环体根本不会触及 kind=file，兜底分支失效。
	// 但 ADR-041 的承诺与 kind 是否有实例无关——file 是宿主持有协议边界（pathroot）
	// 的 kind，命令必须存在，否则 `loom file write --path ../..` 会退化成
	// `unknown command "file"`，L2 边界校验（PATH_VIOLATION）就永远产生不了。
	if _, ok := c.specs["file"]; !ok {
		c.specs["file"] = map[string]*capabilitySpec{}
	}
	mergeFallbackSpecs(c, "file", seenKind)

	sort.Strings(c.kinds)
	return c
}

// mergeFallbackSpecs 为「宿主持有协议边界」的 kind 兜底生成能力命令。
//
// 只有 file（pathroot 边界）需要兜底：即便插件未安装，也要让 `loom file write`
// 等命令存在，使 L2 越界校验（PATH_VIOLATION）先于 L3 插件定位产生。兜底 spec
// 的入参 schema 只含边界校验所需的键（path 等），出参 schema 为空——真正执行时
// session.bind 会因插件缺失返回 PLUGIN_UNAVAILABLE，不会走到 Invoke。
func mergeFallbackSpecs(c *catalog, kind string, seenKind map[string]bool) {
	if kind != "file" {
		return
	}
	fallbacks := map[string]*capabilitySpec{
		"file.list": {
			capability: "file.list", name: "list", kind: "file",
			props: map[string]any{"path": map[string]any{"type": "string"}},
		},
		"file.open": {
			capability: "file.open", name: "open", kind: "file",
			props: map[string]any{
				"path":      map[string]any{"type": "string"},
				"offset":    map[string]any{"type": "integer"},
				"max_bytes": map[string]any{"type": "integer"},
			},
		},
		"file.write": {
			capability: "file.write", name: "write", kind: "file",
			props: map[string]any{
				"path": map[string]any{"type": "string"},
				"data": map[string]any{"type": "string"},
			},
		},
		"file.delete": {
			capability: "file.delete", name: "delete", kind: "file",
			props: map[string]any{"path": map[string]any{"type": "string"}},
		},
	}
	for capName, spec := range fallbacks {
		if _, exists := c.specs[kind][capName]; !exists {
			c.specs[kind][capName] = spec
		}
	}
	if !seenKind[kind] {
		seenKind[kind] = true
		c.kinds = append(c.kinds, kind)
	}
}

// dynamicKindCmds 从 catalog 生成 `loom <kind> <capability>` 命令树。
func (c *catalog) dynamicKindCmds() []*cobra.Command {
	cmds := make([]*cobra.Command, 0, len(c.kinds))
	for _, kind := range c.kinds {
		kindSpecs := c.specs[kind]
		names := make([]string, 0, len(kindSpecs))
		for capName := range kindSpecs {
			names = append(names, capName)
		}
		sort.Strings(names)

		group := &cobra.Command{Use: kind, Short: kind + " 能力"}
		for _, capName := range names {
			spec := kindSpecs[capName]
			group.AddCommand(spec.command())
		}
		cmds = append(cmds, group)
	}
	return cmds
}

// command 为单个能力生成子命令。
//
// flag 名 = 入参 schema 键名的 kebab-case 形式（`max_messages` → `--max-messages`），
// 与宿主自有 flag（`--instance` / `--timeout`）及文档契约一致（09 §8.3 的
// `--max-bytes` / `--max-messages`）。运行时收集 flag 再映射回 snake_case 键名
// 填入 params（见 run 的 flagToParam）。
func (spec *capabilitySpec) command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   spec.name,
		Short: spec.capability,
		RunE: func(cmd *cobra.Command, args []string) error {
			return spec.run(cmd)
		},
	}
	// flag 从入参 schema properties 推导（type → cobra flag 类型）
	propNames := make([]string, 0, len(spec.props))
	for name := range spec.props {
		propNames = append(propNames, name)
	}
	sort.Strings(propNames)
	for _, name := range propNames {
		prop, _ := spec.props[name].(map[string]any)
		flagType, _ := prop["type"].(string)
		desc, _ := prop["description"].(string)
		addFlag(cmd, flagName(name), flagType, desc)
	}
	return cmd
}

// flagName 把入参 schema 键名（snake_case）转成 CLI flag 名（kebab-case）。
// 契约：能力入参在命令行以 `--max-messages` 出现（09 §8.3 / README），
// 与 JSON 键名 `max_messages` 只在分隔符上不同，语义一一对应。
func flagName(schemaKey string) string {
	return strings.ReplaceAll(schemaKey, "_", "-")
}

// addFlag 按 schema 类型注册 flag（string/integer/number/boolean；其余按 string）。
func addFlag(cmd *cobra.Command, name, flagType, desc string) {
	switch flagType {
	case "integer":
		cmd.Flags().Int64(name, 0, desc)
	case "number":
		cmd.Flags().Float64(name, 0, desc)
	case "boolean":
		cmd.Flags().Bool(name, false, desc)
	default: // string / 未声明类型 / array / object 等 → 字符串透传
		cmd.Flags().String(name, "", desc)
	}
}

// run 执行能力：收集 flag → params → session.runInvoke。
//
// 参数形状校验分两层：
//   - 协议级（宿主）：--instance 必须指定（newSession）、file 的 pathroot 越界。
//   - 能力级（插件）：required、范围、语义——由插件在 Handler.Invoke 里校验，
//     宿主不代劳（宿主不解释业务语义）。
func (spec *capabilitySpec) run(cmd *cobra.Command) error {
	s, fail := newSession(cmd, spec.kind, spec.capability, instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	params := map[string]any{}
	for name, propAny := range spec.props {
		prop, _ := propAny.(map[string]any)
		flagType, _ := prop["type"].(string)
		fl := flagName(name) // flag 名是 kebab-case；params 键是 schema 键名（snake_case）
		switch flagType {
		case "integer":
			if cmd.Flags().Changed(fl) {
				v, _ := cmd.Flags().GetInt64(fl)
				params[name] = v
			}
		case "number":
			if cmd.Flags().Changed(fl) {
				v, _ := cmd.Flags().GetFloat64(fl)
				params[name] = v
			}
		case "boolean":
			v, _ := cmd.Flags().GetBool(fl)
			params[name] = v
		default:
			if cmd.Flags().Changed(fl) {
				v, _ := cmd.Flags().GetString(fl)
				params[name] = v
			} else {
				v, _ := cmd.Flags().GetString(fl)
				if v != "" {
					params[name] = v
				}
			}
		}
	}

	// file 能力的协议级安全边界：path 参数过 pathroot.Within（宿主声明式判定）。
	if spec.kind == "file" {
		if fail := spec.enforcePathRoot(s, params); fail != nil {
			envelope.Emit(fail)
			return nil
		}
	}

	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}

	write := isWriteCapability(spec.capability)
	envelope.Emit(s.runInvoke(params, write, capabilityDetail(spec.capability, params)))
	return nil
}

// enforcePathRoot 对 file 能力的 path 参数做 root 边界归一化（PATH_VIOLATION）。
func (spec *capabilitySpec) enforcePathRoot(s *session, params map[string]any) *envelope.Envelope {
	p, ok := params["path"].(string)
	if !ok {
		return nil // 无 path 参数（非路径型 file 能力）
	}
	norm, err := pathroot.Within(s.inst.Root, p)
	if err != nil {
		s.auditLog(audit.EventBoundaryDeny, "path="+p+" "+typesMsg(err))
		return s.fail(typesCode(err), typesMsg(err))
	}
	params["path"] = norm
	return nil
}

// isWriteCapability 判定能力是否属写路径（审计触发点②）。
//
// 元驱动下不枚举能力名，改用启发式：能力名后缀含 write/delete/set/publish/put
// 视为写。这是**审计可观测性分类**，不是授权层——写不写由目标系统决定，此处
// 只决定「是否记 write_invoke/write_result 审计」。
func isWriteCapability(capability string) bool {
	for _, suffix := range []string{".write", ".delete", ".set", ".publish", ".put", ".del", ".remove"} {
		if hasSuffix(capability, suffix) {
			return true
		}
	}
	return false
}

func hasSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

// capabilityDetail 生成审计 detail 摘要（写能力记录参数键值，脱敏由 audit 层做）。
func capabilityDetail(capability string, params map[string]any) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprint(params[k]))
	}
	return capability + " " + joinKV(parts)
}

func joinKV(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " "
		}
		out += p
	}
	return out
}
