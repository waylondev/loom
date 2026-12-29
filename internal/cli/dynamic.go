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
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/audit"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/pathroot"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/internal/schemacheck"
)

// capabilitySpec 是一个能力的完整自述（供命令生成与 schema 自省共用）。
type capabilitySpec struct {
	capability string          // 能力名（如 db.query）
	name       string          // 子命令名（如 query）
	kind       string          // 能力所属 kind（如 db）
	props      map[string]any  // 入参 draft-07 properties（来自 config_schemas）
	required   []string        // 入参 required 键
	output     json.RawMessage // 出参 schema（来自 output_schemas，可空）

	// write 是插件显式声明的写路径标记（ADR-043）；writeKnown=false 表示插件
	// 未声明 write_capabilities（旧插件），此时回退能力名后缀启发式。
	write      bool
	writeKnown bool

	// desc / deprecated 是能力的**展示元数据**（ADR-136）：来自实例级声明的
	// `description:` 与 `deprecated:`，只影响 help 与自省，不参与任何判定。
	desc       string
	deprecated bool

	// boundaries 是插件声明的声明式边界列表（ADR-043，ADR-045 起支持一条能力
	// 声明多个边界参数）。宿主只实现机制（pathroot 归一化 + 越界判定），边界
	// 参数名归插件——宿主不再出现 `if kind == "file"`。
	boundaries []*registry.Boundary
	// boundary 列表之外，spec 还记录来源插件与实例归属——`loom schema` 直接复用
	// 这份目录（ADR-046：自省与命令树同源，避免两份扫描各自漂移）。
	plugin string

	// siblings 是「同一能力被多个插件声明」时的逐插件声明（key = "kind:driver"）。
	//
	// 为什么需要：能力名是**命令面**的唯一键（`loom mq publish` 只有一个），
	// 但能力签名是**插件自述**的（ADR-041）——两个插件可以同名能力、不同入参/
	// 出参（实测：mq-kafka 的 publish 出参 {partition,offset}，mq-mqtt 多一个
	// retain 且 required）。若用「首个声明者」的声明去校验另一个插件的真实结果，
	// 健康调用会被判成缺键（假 warnings）。因此：
	//   - 命令面的 flag = 各插件声明属性的**并集**（不让后声明的插件的能力从 CLI 消失，
	//     也不让 flag 集随 config 书写顺序漂移）；
	//   - 运行期校验（边界 / enum / 出参对账 / 写审计分类）= **本次实例所属插件**的声明；
	//   - 自省视图（loom schema）= 顶层给确定性 primary + `plugins` 数组给逐插件精确声明。
	siblings map[string]*capabilitySpec

	// propOwners 记录每个入参键是**哪些**兄弟插件声明的（key = snake_case 键名，
	// value = 排序后的插件引用）。命令面 flag 是并集，所以 help 里必须说清
	// "这个 flag 只有某某驱动收"——否则 agent 在 mongo 实例上看到 `--sql`
	// （描述还写着 PostgreSQL 方言），照着抄必被 BAD_ARGUMENT 打回（ADR-117）。
	propOwners map[string][]string
}

// canonicalRef 把配置里的插件引用归一成 "kind:driver"（两种写法都允许，见
// config.ParsePluginRef；catalog 的键必须唯一，不能同一插件有两种键）。
func canonicalRef(ref string) string {
	k, d, err := parseRef(ref)
	if err != nil {
		return ref
	}
	return k + ":" + d
}

// forInstance 取本次调用实例所属插件的声明（无逐插件声明时回退到聚合 spec——
// 内建兜底与单插件场景走这条路径）。
func (spec *capabilitySpec) forInstance(pluginRef string) *capabilitySpec {
	if len(spec.siblings) == 0 {
		return spec
	}
	if sub, ok := spec.siblings[canonicalRef(pluginRef)]; ok && sub != nil {
		return sub
	}
	return spec
}

// addDeclaredCap 登记一条**实例级**能力声明（ADR-125）。
//
// 与 addCap 的区别只在声明来源：addCap 读插件 manifest，这里读 config 里该实例的
// `capabilities:`（通常是生成物，例如一份 OpenAPI 文档展开出的 N 个 operation）。
// 聚合规则（siblings/并集/finalizeVariants）完全复用——实例级声明就是"同一个
// capability 的又一个声明者"，宿主不需要第二套合并逻辑。
func (c *catalog) addDeclaredCap(kind, capName, pluginRef string, decl config.CapabilityDecl) {
	c.mergeCap(kind, capName, pluginRef, func() *capabilitySpec {
		return newCapSpecFromDecl(kind, capName, pluginRef, decl)
	})
}

// noteCapInstance 记"该实例提供该能力"。
//
// 同一 (capability, id, plugin) 只记一次：一条能力可能同时由 manifest 与实例级声明
// 表达（ADR-125 允许），自省视图不该把同一个实例列两遍。
func (c *catalog) noteCapInstance(capName, id, plugin string) {
	for _, e := range c.capInstances[capName] {
		if e["id"] == id && e["plugin"] == plugin {
			return
		}
	}
	c.capInstances[capName] = append(c.capInstances[capName], map[string]any{
		"id":     id,
		"plugin": plugin,
	})
}

// newCapSpecFromDecl 把实例级声明翻成 capabilitySpec（不做任何协议解释）。
func newCapSpecFromDecl(kind, capName, pluginRef string, decl config.CapabilityDecl) *capabilitySpec {
	name := capName
	if len(name) > len(kind)+1 && name[:len(kind)+1] == kind+"." {
		name = name[len(kind)+1:]
	}
	spec := &capabilitySpec{capability: capName, name: name, kind: kind, plugin: pluginRef}
	if decl.Input != nil {
		if raw, err := json.Marshal(decl.Input); err == nil {
			spec.props, spec.required = parseParamSchema(raw)
		}
	}
	if decl.Output != nil {
		if raw, err := json.Marshal(decl.Output); err == nil {
			spec.output = raw
		}
	}
	// 展示元数据：有就说，没有就空——不替插件编说明。
	spec.desc = decl.Description
	spec.deprecated = decl.Deprecated
	// 声明了 write 就是显式分类（writeKnown=true）；没声明则沿用后缀启发式（ADR-043）。
	// 注意：这里**不能**把"没写 write: true"当成 writeKnown——那会让一个只声明了
	// 部分能力的实例把兄弟插件的写分类一起改成"已知且非写"。
	if decl.Write {
		spec.writeKnown = true
		spec.write = true
	}
	return spec
}

func newCapSpec(kind, capName, pluginRef string, m *registry.Manifest) *capabilitySpec {
	name := capName
	if len(name) > len(kind)+1 && name[:len(kind)+1] == kind+"." {
		name = name[len(kind)+1:]
	}
	spec := &capabilitySpec{capability: capName, name: name, kind: kind, plugin: pluginRef}
	if raw, ok := m.ConfigSchemas[capName]; ok {
		spec.props, spec.required = parseParamSchema(raw)
	}
	if raw, ok := m.OutputSchemas[capName]; ok {
		spec.output = raw
	}
	// ADR-043：写标记与边界由插件声明（数据），宿主只做机制。
	if len(m.WriteCapabilities) > 0 {
		spec.writeKnown = true
		spec.write = hasCapStr(m.WriteCapabilities, capName)
	}
	for i := range m.Boundaries {
		b := &m.Boundaries[i]
		// 一条能力可声明多个边界参数（ADR-045：如 path + target）。
		if b.Capability == "" || b.Capability == capName {
			spec.boundaries = append(spec.boundaries, b)
		}
	}
	return spec
}

// mergeProps 把 other 声明的属性并入 base（**只补缺，不覆盖**）。
// 目的只有一个：命令面 flag 取各插件声明的并集，不随 config 顺序漂移。
func mergeProps(base map[string]any, other map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range other {
		if _, ok := base[k]; !ok {
			base[k] = v
		}
	}
	return base
}

// finalizeVariants 为多插件声明的能力挑出**确定性 primary**（按插件引用字典序最小），
// 并让顶层字段（plugin/properties/required/output/boundaries）描述 primary——
// 03 §5.2 要求宿主自合成的结构稳定：否则同一份 config 改一下书写顺序，
// 自省视图的 plugin 字段就变了。
func (spec *capabilitySpec) finalizeVariants() {
	if len(spec.siblings) <= 1 {
		return
	}
	refs := make([]string, 0, len(spec.siblings))
	for ref := range spec.siblings {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	primary := spec.siblings[refs[0]]
	spec.plugin = primary.plugin
	spec.required = primary.required
	spec.output = primary.output
	spec.boundaries = primary.boundaries
	spec.write, spec.writeKnown = primary.write, primary.writeKnown
}

// catalog 是「配置实例 + manifest」扫描出的能力目录。
// annoKind 标记"这条命令属于某个 kind 的动态能力子树"（root 的 PreRun 守卫用）。
const annoKind = "loom.kind"

type catalog struct {
	// kind → 能力名 → spec（同一能力多插件声明时取首个）
	specs map[string]map[string]*capabilitySpec
	// kind 列表（稳定排序，供命令树生成顺序确定）
	kinds []string
	// 能力名 → 可用实例列表（id + plugin），供自省视图（ADR-046）
	capInstances map[string][]map[string]any
	// err 是"配置与声明面自相矛盾"时的第一处硬错误（ADR-126）。
	//
	// 为什么在这里而不在 config.Validate：这些冲突只有读过 manifest 才知道
	// （config 不能反向依赖插件），而这里是唯一"配置 + manifest 同时在手"的地方。
	// 记录第一处即返回，避免同一个错误被后面 11 个实例重印一遍。
	err error
}

// noteErr 记下第一处硬错误（后续冲突不再覆盖：先到的那处离用户最近）。
func (c *catalog) noteErr(err error) {
	if c.err == nil {
		c.err = err
	}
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
	c := &catalog{specs: map[string]map[string]*capabilitySpec{}, capInstances: map[string][]map[string]any{}}
	seenKind := map[string]bool{}

	// 先定位（找二进制），再**并行**读 manifest，最后串行聚合。
	// 为什么并行：冷缓存时每个 manifest 是一次插件进程启动（Windows ≈80–150ms），
	// 串行 11 个实例 ≈1.5–2.5s，且这笔开销在**每条命令**上都要付一次（命令树要先建）。
	// 聚合仍需串行：specs/capInstances 是共享 map，顺序决定命令树输出顺序。
	type instPlan struct {
		inst   config.Instance
		kind   string
		driver string
		bin    string
		found  bool
		m      *registry.Manifest
	}
	plans := make([]instPlan, 0, len(cfg.Instances))
	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		p := instPlan{inst: inst, kind: kind, driver: driver}
		if perr == nil {
			if bin, ferr := registry.Find(kind, driver, env.pluginDir); ferr == nil {
				p.bin, p.found = bin, true
			}
		}
		plans = append(plans, p)
	}

	// 并行读 manifest：缓存命中时是 1ms 级，冷缓存时付"最慢的那一个"而不是 11 个相加。
	var wg sync.WaitGroup
	sem := make(chan struct{}, manifestWorkers)
	for i := range plans {
		if !plans[i].found {
			continue
		}
		wg.Add(1)
		go func(p *instPlan) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if m, merr := registry.ReadManifestCached(env.home, p.bin, []string{}); merr == nil {
				p.m = m
			}
		}(&plans[i])
	}
	wg.Wait()

	for _, p := range plans {
		if p.kind == "" {
			continue
		}
		// 实例级能力声明（ADR-125）：先记，与插件是否安装无关。
		// 为什么在"找不到插件就 continue"之前：声明面已经说了这个实例能做什么，
		// 命令就该在树上——调用时由 L3 给出 PLUGIN_UNAVAILABLE（"装插件"），
		// 而不是 unknown command（"这个能力不存在"，与声明自相矛盾）。
		if len(p.inst.Capabilities) > 0 {
			// 实例声明与同一插件的 manifest 撞名：宿主会把它当成"同一能力的另一个
			// 变体"合并，flag 归属按变体切分——于是 manifest 那份的 `--path` 被划给
			// "兄弟插件"，内建能力当场不可用，而报错看起来像调用方写错了 flag
			// （实测：operationId=get 能让 `loom http get --path` 失效）。声明面
			// 重复表达同一件事只有一种正确结果：解析期就拒绝（ADR-126）。
			if p.m != nil {
				for capName := range p.inst.Capabilities {
					if hasCapability(p.m.Capabilities, capName) {
						c.noteErr(fmt.Errorf(
							"instance %q: 能力 %q 已由插件 %s 的 manifest 声明，实例声明不得重复表达同一能力（会给同一命令造出互斥的 flag 表）；请改名或删掉这条声明",
							p.inst.ID, capName, p.inst.Plugin))
						break
					}
				}
			}
			if _, ok := c.specs[p.kind]; !ok {
				c.specs[p.kind] = map[string]*capabilitySpec{}
			}
			names := make([]string, 0, len(p.inst.Capabilities))
			for capName := range p.inst.Capabilities {
				names = append(names, capName)
			}
			sort.Strings(names) // 命令树/自省输出必须确定
			for _, capName := range names {
				c.noteCapInstance(capName, p.inst.ID, p.inst.Plugin)
				c.addDeclaredCap(p.kind, capName, canonicalRef(p.inst.Plugin), p.inst.Capabilities[capName])
			}
			if !seenKind[p.kind] {
				seenKind[p.kind] = true
				c.kinds = append(c.kinds, p.kind)
			}
		}
		// 插件未安装 / manifest 不可读：仅 file 类保留协议边界兜底，其余跳过。
		if !p.found || p.m == nil {
			if _, ok := c.specs[p.kind]; !ok {
				c.specs[p.kind] = map[string]*capabilitySpec{}
			}
			mergeFallbackSpecs(c, p.kind, seenKind)
			continue
		}
		if _, ok := c.specs[p.kind]; !ok {
			c.specs[p.kind] = map[string]*capabilitySpec{}
		}
		for _, capName := range p.m.Capabilities {
			// 实例归属先记：同能力多插件时，"哪些实例能用"仍要完整（自省视图用）。
			c.noteCapInstance(capName, p.inst.ID, p.inst.Plugin)
			c.addCap(p.kind, capName, canonicalRef(p.inst.Plugin), p.m)
		}
		if !seenKind[p.kind] {
			seenKind[p.kind] = true
			c.kinds = append(c.kinds, p.kind)
		}
	}
	// 遍历结束后补齐内建兜底：catalog 是按 config 的 instance 驱动的，若配置里没有
	// 某 kind 的实例，循环体根本不触及它。但「插件未安装也要有命令、让 L2 边界校验
	// 先于 L3 插件定位」（ADR-020）与"有没有实例"无关——兜底表是**数据**，见
	// builtinFallbacks，新增需要兜底的 kind 只是加一条表项，宿主逻辑零改动。
	for kind := range builtinFallbacks {
		if _, ok := c.specs[kind]; !ok {
			c.specs[kind] = map[string]*capabilitySpec{}
		}
		mergeFallbackSpecs(c, kind, seenKind)
	}

	// 命令面按**已安装插件**补齐（ADR-105）：上面那圈只遍历 config 里的实例，
	// 于是"插件装了但没声明实例"的能力在命令树上不存在，调用时退化成
	// `unknown command "<kind>"`——agent 从 `loom schema` 明明看得到这个能力。
	// 这里把插件目录里每个可解析的二进制读一遍 manifest（走缓存，命中时零进程），
	// 把它的能力挂进 specs：命令存在、schema 可见、执行时由 bind 报 UNKNOWN_INSTANCE。
	addInstalledPlugins(c, env)
	c.checkCommandNames()

	sort.Strings(c.kinds)
	return c
}

// checkCommandNames 拒绝"两个能力名归一成同一条命令"（ADR-126）。
//
// 能力名允许 `_` 与 `-`，命令名把 `_` 换成 `-`：于是 `http.list_pets` 与
// `http.list-pets` 是两个合法但同形的能力。同一条命令不可能同时是两件事，
// cobra 会静默留一个——正是"少了一条能力但没人知道"的形态。
func (c *catalog) checkCommandNames() {
	for _, kind := range c.kinds {
		seen := map[string]string{}
		names := make([]string, 0, len(c.specs[kind]))
		for capName := range c.specs[kind] {
			names = append(names, capName)
		}
		sort.Strings(names)
		for _, capName := range names {
			cmd := flagName(capName[len(kind)+1:])
			if prev, dup := seen[cmd]; dup {
				c.noteErr(fmt.Errorf(
					"能力 %q 与 %q 归一成同一条命令 %q（`_` 与 `-` 在命令名上是同一个字符）；请改名，否则总有一条能力从命令面上消失",
					prev, capName, cmd))
				continue
			}
			seen[cmd] = capName
		}
	}
}

// hasCapability 判断 manifest 的能力列表里是否已有该能力名。
func hasCapability(caps []string, name string) bool {
	for _, c := range caps {
		if c == name {
			return true
		}
	}
	return false
}

// addInstalledPlugins 把插件目录里已安装的能力并进命令目录（ADR-105）。
//
// 与实例无关：capInstances 只记配置里的实例（自省视图的"哪些实例能用"），
// 这里只补"能力存在"这一件事。
func addInstalledPlugins(c *catalog, env env) {
	entries, rerr := os.ReadDir(env.pluginDir)
	if rerr != nil {
		// 目录不存在/不可读：没有可补的插件（不是错误——没装就是没装）
		return
	}
	type installed struct {
		name, kind, driver, bin string
		m                       *registry.Manifest
	}
	list := make([]installed, 0, len(entries))
	for _, e := range entries {
		kind, driver, ok := parseBinaryName(e.Name())
		if !ok {
			continue
		}
		list = append(list, installed{
			name: e.Name(), kind: kind, driver: driver,
			bin: filepath.Join(env.pluginDir, e.Name()),
		})
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, manifestWorkers)
	for i := range list {
		wg.Add(1)
		go func(p *installed) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if m, merr := registry.ReadManifestCached(env.home, p.bin, []string{}); merr == nil {
				p.m = m
			}
		}(&list[i])
	}
	wg.Wait()
	for _, p := range list {
		if p.m == nil {
			continue
		}
		ref := p.kind + ":" + p.driver
		for _, capName := range p.m.Capabilities {
			c.addCap(p.kind, capName, ref, p.m)
		}
		if !seenKindOf(c, p.kind) {
			c.kinds = append(c.kinds, p.kind)
		}
	}
}

// seenKindOf 判断某 kind 是否已进 kinds（插件补全时避免重复追加）。
func seenKindOf(c *catalog, kind string) bool {
	for _, k := range c.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// builtinFallbacks 是「插件未安装也要生成命令」的内建声明表（ADR-020 L2 先于 L3）。
//
// 为什么需要兜底：边界校验（PATH_VIOLATION）发生在 bind（定位插件）之前。若命令
// 本身不存在，越界请求会退化成 `unknown command`，L2 就永远产生不了结论。
//
// 为什么是数据：把"哪些 kind 需要兜底、兜底哪些能力、边界参数叫什么"写成表，
// 而不是宿主里的 kind 判断——这样新增 kind（对象存储、数据库导出目录…）要兜底
// 时只加一条数据。
//
// 兜底 spec 的入参只含边界校验所需的键（path 等），出参为空——真正执行时
// session.bind 会因插件缺失返回 PLUGIN_UNAVAILABLE，不会走到 Invoke。
var builtinFallbacks = map[string]map[string]*capabilitySpec{
	"file": {
		"file.list": {
			capability: "file.list", name: "list", kind: "file",
			props:      map[string]any{"path": map[string]any{"type": "string"}},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
		},
		"file.open": {
			capability: "file.open", name: "open", kind: "file",
			required: []string{"path"},
			props: map[string]any{
				"path":      map[string]any{"type": "string"},
				"offset":    map[string]any{"type": "integer"},
				"max_bytes": map[string]any{"type": "integer"},
			},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
		},
		"file.write": {
			capability: "file.write", name: "write", kind: "file",
			required: []string{"path"},
			props: map[string]any{
				"path": map[string]any{"type": "string"},
				"data": map[string]any{"type": "string"},
			},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
			write:      true,
			writeKnown: true,
		},
		"file.delete": {
			capability: "file.delete", name: "delete", kind: "file",
			required:   []string{"path"},
			props:      map[string]any{"path": map[string]any{"type": "string"}},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
			write:      true, writeKnown: true,
		},
		"file.stat": {
			capability: "file.stat", name: "stat", kind: "file",
			required:   []string{"path"},
			props:      map[string]any{"path": map[string]any{"type": "string"}},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
		},
		"file.rename": {
			capability: "file.rename", name: "rename", kind: "file",
			required: []string{"from", "to"},
			props: map[string]any{
				"from": map[string]any{"type": "string"},
				"to":   map[string]any{"type": "string"},
			},
			boundaries: []*registry.Boundary{
				{Capability: "file.rename", Param: "from", Source: "root"},
				{Capability: "file.rename", Param: "to", Source: "root"},
			},
			write: true, writeKnown: true,
		},
		"file.mkdir": {
			capability: "file.mkdir", name: "mkdir", kind: "file",
			required:   []string{"path"},
			props:      map[string]any{"path": map[string]any{"type": "string"}},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
			write:      true, writeKnown: true,
		},
		"file.chmod": {
			capability: "file.chmod", name: "chmod", kind: "file",
			required: []string{"path", "mode"},
			props: map[string]any{
				"path": map[string]any{"type": "string"},
				"mode": map[string]any{"type": "integer"},
			},
			boundaries: []*registry.Boundary{{Param: "path", Source: "root"}},
			write:      true, writeKnown: true,
		},
	},
}

// addCap 登记一个插件对某能力的声明（聚合与去重规则集中在这一处，见 siblings 注释）。
//
// 聚合 spec 与逐插件 spec 是**两个对象**：finalizeVariants 会把 primary 的
// plugin/required/output 写到聚合 spec 上，若聚合对象本身就是某个 sibling
// （首个声明者），那次覆盖会污染该插件的精确声明——自省会变成"两个变体都写着
// primary"。故聚合对象单独构造、props 单独拷贝。
func (c *catalog) addCap(kind, capName, pluginRef string, m *registry.Manifest) {
	c.mergeCap(kind, capName, pluginRef, func() *capabilitySpec {
		return newCapSpec(kind, capName, pluginRef, m)
	})
}

// mergeCap 是能力聚合（siblings / 入参并集 / 变体收尾，ADR-041）的**唯一**实现。
// 声明来源有两处——插件 manifest（addCap）与实例级声明（addDeclaredCap）——但
// "同一个 capability 被多个声明者表达"这件事只允许有一种合并规则，否则两处一漂移，
// help 里的 flag 表就与 `schema` 对不上。
//
// build 每次产出一个**新的** spec：聚合体（cur）与各声明者（siblings）必须是不同对象，
// 否则合并第二个声明者的入参时会就地改掉第一个变体的入参（自省视图串味）。
func (c *catalog) mergeCap(kind, capName, pluginRef string, build func() *capabilitySpec) {
	if c.specs[kind] == nil {
		c.specs[kind] = map[string]*capabilitySpec{}
	}
	sub := build()
	cur, exists := c.specs[kind][capName]
	if !exists {
		cur = build()
		cur.props = mergeProps(nil, sub.props)
		cur.siblings = map[string]*capabilitySpec{pluginRef: sub}
		cur.propOwners = map[string][]string{}
		cur.noteOwners(pluginRef, sub.props)
		c.specs[kind][capName] = cur
		cur.finalizeVariants()
		return
	}
	if cur.siblings == nil {
		cur.siblings = map[string]*capabilitySpec{canonicalRef(cur.plugin): cur}
	}
	if _, dup := cur.siblings[pluginRef]; !dup {
		cur.siblings[pluginRef] = sub
	}
	cur.props = mergeProps(cur.props, sub.props)
	if cur.propOwners == nil {
		cur.propOwners = map[string][]string{}
	}
	cur.noteOwners(pluginRef, sub.props)
	cur.finalizeVariants()
}

// noteOwners 记下 ref 声明了 props 里的哪些键（同一键重复登记只保留一次）。
func (spec *capabilitySpec) noteOwners(ref string, props map[string]any) {
	for name := range props {
		dup := false
		for _, have := range spec.propOwners[name] {
			if have == ref {
				dup = true
				break
			}
		}
		if !dup {
			spec.propOwners[name] = append(spec.propOwners[name], ref)
		}
	}
}

// mergeFallbackSpecs 按内建表补齐兜底能力（仅补齐未声明者，插件声明优先）。
func mergeFallbackSpecs(c *catalog, kind string, seenKind map[string]bool) {
	fallbacks, ok := builtinFallbacks[kind]
	if !ok {
		return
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
		// echo 是唯一保留静态命令面的 kind（newEchoCmd：message 是位置参数，
		// flag 推导不覆盖位置语义）。静态 `echo` 已在 root 上注册，动态树再建一棵
		// 同名子树会让 help 出现两条 echo、且 `loom echo echo` 被静态命令吃掉——
		// 这里跳过 echo kind，保持「一个 kind 只有一种命令面」（09 §8.49）。
		if kind == "echo" {
			continue
		}
		kindSpecs := c.specs[kind]
		names := make([]string, 0, len(kindSpecs))
		for capName := range kindSpecs {
			names = append(names, capName)
		}
		sort.Strings(names)

		// annotation 是"这是能力命令"的唯一标记：root 的 PreRun 守卫据此把
		// 配置冲突归因成 CONFIG_INVALID，而不会误伤 audit/plugin/config 这类
		// 嵌套的元命令（它们与能力面无关，配置坏了也该照常工作，ADR-126）。
		group := &cobra.Command{Use: kind, Short: kind + " 能力", Annotations: map[string]string{annoKind: kind}}
		// 群组命令必须可运行：cobra 对「不可运行的父命令 + 不认识的子命令」走
		// ErrHelp（打印用法、退出 0、**不发信封**）——对 agent 来说，一次拼错的
		// 能力名就等于"成功且无输出"（ADR-074/ADR-110）。提示文案与静态分组共用
		// 一个入口（applyVerbHint），不再出现"能力 vs 子命令"两套说法（D-13）。
		group.Args = cobra.ArbitraryArgs
		group.RunE = func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			env := envelope.Fail(kind, "BAD_ARGUMENT", verbMessage(cmd, args[0]),
				envelope.ExitBadArgs, 0)
			applyVerbHint(cmd, args[0], env)
			envelope.Emit(env)
			return nil
		}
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
		// 命令名 = 能力名去掉 kind 前缀后的 kebab 形态（`http.list_pets` → `loom http list-pets`）。
		// 能力名是**声明键**（保持 snake，与 config/manifest 同一写法），命令名是**人按的**，
		// 两者用同一条替换规则（_ → -）关联，不再有第二套命名约定。
		Use:   flagName(spec.name),
		Short: spec.short(),
		// 能力命令的入参全部是 flag（ADR-041 由 schema 推导）。多余的位置参数
		// 一律拒绝，且必须说清"这是多给的位置参数"——用 cobra.NoArgs 会报成
		// `unknown command`，把"多写了一个词"说成"命令名拼错"（ADR-110 D-12）。
		Args: noPositional,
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
		addFlag(cmd, flagName(name), spec.annotateProp(name, prop))
	}
	return cmd
}

// short 是命令在 help 里的一行说明（ADR-136）。
//
// 有 description 就用它（spec 派生能力在此之前只有 `http.get_pet_by_id` 这种"能力名复读"，
// 相当于没说明）；废弃能力在最前面加标记——放在最前面是为了让 `--help` 的一列 Short
// 对齐时一眼扫出来，而不是藏在句尾。
func (spec *capabilitySpec) short() string {
	s := spec.capability
	if spec.desc != "" {
		s = spec.desc
	}
	if spec.deprecated {
		s = "【已废弃】" + s
	}
	return s
}

// annotateProp 为"只有部分兄弟插件声明"的入参补一句归属说明（ADR-117）。
//
// 命令面的 flag 是并集（一个能力名只有一条命令），所以 mongo 实例下也能看到
// `--sql`——但它的描述属于 postgres。只说"这是 flag"而不说"谁收"，agent 就会
// 照着抄然后在运行期吃 BAD_ARGUMENT。这里把归属写进 help，运行期仍 fail-closed。
// 返回的是浅拷贝，不改动共享的 props（自省视图还要用原描述）。
func (spec *capabilitySpec) annotateProp(name string, prop map[string]any) map[string]any {
	owners := spec.propOwners[name]
	if len(owners) == 0 || len(owners) >= len(spec.siblings) {
		return prop // 全体声明（或无从判定）→ 无需归属说明
	}
	desc, _ := prop["description"].(string)
	// 只留驱动名：6 个 db 驱动同屏时，`db:file/db:mongo/...` 前缀会把每条 flag
	// 撑成两行，跟"归属"要传达的信息无关（ADR-118）。方括号记号的含义在
	// docs/03 只定义一次，这里不复述"其他驱动会 BAD_ARGUMENT"。
	short := make([]string, 0, len(owners))
	for _, ref := range owners {
		if i := strings.LastIndex(ref, ":"); i >= 0 {
			short = append(short, ref[i+1:])
			continue
		}
		short = append(short, ref)
	}
	sort.Strings(short)
	hint := "[仅 " + strings.Join(short, "/") + "]"
	cp := make(map[string]any, len(prop))
	for k, v := range prop {
		cp[k] = v
	}
	cp["description"] = withHint(desc, hint)
	return cp
}

// flagName 把入参 schema 键名（snake_case）转成 CLI flag 名（kebab-case）。
// 契约：能力入参在命令行以 `--max-messages` 出现（09 §8.3 / README），
// 与 JSON 键名 `max_messages` 只在分隔符上不同，语义一一对应。
func flagName(schemaKey string) string {
	return strings.ReplaceAll(schemaKey, "_", "-")
}

//	addFlag 按 schema 类型注册 flag。
//
//	标量四种（string/integer/number/boolean）之外，array 与 object 也必须是
//	**一等入参类型**——否则结构化协议（S3 metadata、Mongo filter、Kafka headers、
//	批量 paths）只能靠 agent 自己拼字符串，schema 自省的意义就没了。
//
//	array  → StringSlice：`--k a --k b`，或 `--k a,b`（与 instance.config 的序列
//		         约定一致）；元素类型由 items.type 还原（见 arrayValues）。
//	object → String 承载 JSON 文本，由宿主 json.Unmarshal 还原（不猜、不改写，
//		         非法 JSON 直接 BAD_ARGUMENT）。
//
// 声明变厚（ADR-045）：`enum` 只影响 help 文本与运行期校验（集合由插件自述，
// 不是宿主自造的白名单）；`default` 只写进 help，**不注入**——宿主不替调用方
// 决定参数（§2.1「不静默降级」的另一面：也不静默补值）。
func addFlag(cmd *cobra.Command, name string, prop map[string]any) {
	flagType, _ := prop["type"].(string)
	desc, _ := prop["description"].(string)
	desc = withHint(desc, enumHint(prop))
	desc = withHint(desc, defaultHint(prop))
	switch flagType {
	case "integer":
		cmd.Flags().Int64(name, 0, desc)
	case "number":
		cmd.Flags().Float64(name, 0, desc)
	case "boolean":
		cmd.Flags().Bool(name, false, desc)
	case "array":
		if jsonElementArray(prop) {
			// 元素是 JSON 对象时用 StringArray：pflag 的 StringSlice 按逗号做 CSV 切分，
			// 而 `{"a":1,"b":2}` 里必有逗号——切完就成了 `{"a":1`，直接解析失败。
			// 宿主不替调用方切分结构化入参（Mongo filter/pipeline、S3 等）。
			cmd.Flags().StringArray(name, nil, desc)
			break
		}
		cmd.Flags().StringSlice(name, nil, desc)
	case "object":
		cmd.Flags().String(name, "", desc)
	default: // string / 未声明类型 → 字符串透传
		cmd.Flags().String(name, "", desc)
	}
}

// explicitEmptyValue 判断命令行里是否以"空值"形态给了某个 flag：`--f=` 或
// `--f ”`（ADR-119）。
//
// 为什么需要看原始参数：数组入参在 pflag 里是 StringArray，`--f=` 与
// `--f ”` 都被它折成**零个元素**，和 `--f '[]'` 展开后的零个元素长得一样。
// 但前者是"给了一个空的"，后者是"明确要空数组"（pipeline 里等于全表，合法），
// 语义相反。flag 值本身已无信息，只能回到 os.Args 看形态。
func explicitEmptyValue(fl string) bool {
	long := "--" + fl
	for i, a := range os.Args {
		if a == long+"=" {
			return true
		}
		if a == long && i+1 < len(os.Args) && strings.TrimSpace(os.Args[i+1]) == "" {
			return true
		}
	}
	return false
}

// emptyArrayMsg 是"空数组"类报错的文案，必须和该参数**自己的**声明一致（ADR-123）。
//
// 此前一律劝"要表达空数组请显式写 []"，可 documents 声明了 minItems: 1——agent
// 照这句改成 `[]` 会被同一个宿主再拒一次（"至少要 1 个元素…"），提示把人推进
// 死循环。参数不接受空数组时，就该直说"至少给 N 个元素"。
func emptyArrayMsg(fl string, prop map[string]any) string {
	if mi, ok := numberValue(prop["minItems"]); ok && mi >= 1 {
		return fmt.Sprintf("--%s: 不能为空，也不接受空数组（minItems %d）；至少给 %d 个元素",
			fl, int(mi), int(mi))
	}
	return "--" + fl + ": 数组元素不能为空；要表达空数组请显式写 []"
}

// expandJSONArrayFlag 让"元素是 JSON 对象的数组入参"同时接受两种写法（ADR-117）：
//
//	--documents '{"x":1}' --documents '{"x":2}'   // 重复 flag（逐元素）
//	--documents '[{"x":1},{"x":2}]'                // 一整段 JSON 数组文本
//
// 为什么要有第二种：同一件事在 schema 里写的是"对象数组"，而 JSON 的自然写法
// 就是一个数组文本；把它当"一个元素"喂下去，插件只能说"元素不是 JSON 对象"，
// 调用方却认为自己给的就是数组。展开发生在宿主、且只在这类入参上——逗号是元素
// 内部数据，不能被 flag 层切，也不能让"给了数组文本"变成一条费解的报错。
// 判定从严：只有**唯一一个**值且以 `[` 开头才按数组解析；解析失败照原文报错。
// expandJSONArrayFlag 把"整段 JSON 数组文本"展开成逐元素文本（ADR-117/118）。
//
// 对象数组入参（`items.type == object`）有两种等价写法：重复 flag 逐元素给，
// 或一次给 `'[{"a":1},{"a":2}]'`。判定从严，避免把"元素里带方括号"的合法值
// 当数组改写：
//   - 所有值都不以 `[` 开头 → 原样返回（逐元素写法）；
//   - 只有一个值且以 `[` 开头 → 按 JSON 数组展开（允许前导空白）；
//   - 既有数组文本又有别的值 → 报错，而不是让插件去说"第 0 个元素不是对象"
//     （两段输入各自合法，错的是混用，这个"错在哪"只有这一层说得清）；
//   - 空数组 `[]` 展开成**零个元素**并照常下发：是不是合法取决于能力的语义
//     （insert 没有文档毫无意义，aggregate 的空管道等于全表），那是插件的判断，
//     宿主不替它编"要清空请别传"这种它并不知道的话（§6.1.1 三层归属）。
func expandJSONArrayFlag(raw []string) ([]string, error) {
	anyArrayText := false
	for _, v := range raw {
		if strings.HasPrefix(strings.TrimSpace(v), "[") {
			anyArrayText = true
			break
		}
	}
	if !anyArrayText {
		return raw, nil
	}
	if len(raw) > 1 {
		return nil, fmt.Errorf("不要混用数组文本与逐元素写法：要么一次传整段 JSON 数组文本，要么每个元素一个 flag")
	}
	t := strings.TrimSpace(raw[0])
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(t), &items); err != nil {
		return nil, fmt.Errorf("数组文本不是合法 JSON: %v", err)
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, string(it))
	}
	return out, nil
}

// jsonElementArray 判定数组入参的元素是否是 JSON 对象（`items.type == "object"`）。
//
// 判据只看插件自述的 shape，与驱动名无关：这类元素里逗号是数据的一部分，
// 不能被 flag 层当分隔符吃掉。
func jsonElementArray(prop map[string]any) bool {
	items, _ := prop["items"].(map[string]any)
	t, _ := items["type"].(string)
	return t == "object"
}

// enumValues 读 prop 的 enum 声明（[]any 或 []string），非字符串项忽略。
func enumValues(prop map[string]any) []string {
	list, ok := prop["enum"].([]any)
	if !ok {
		if ss, ok := prop["enum"].([]string); ok {
			return ss
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func enumHint(prop map[string]any) string {
	vals := enumValues(prop)
	if len(vals) == 0 {
		return ""
	}
	return "可选: " + strings.Join(vals, "|")
}

func defaultHint(prop map[string]any) string {
	d, ok := prop["default"]
	if !ok || d == nil {
		return ""
	}
	return "default: " + scalarText(d)
}

// scalarText 把 JSON 数字渲染成人读形式：float64 的整数值不能印成 1.048576e+06
// （help 里要能直接抄成参数）。其他类型照 fmt.Sprint。
func scalarText(v any) string {
	if f, ok := v.(float64); ok {
		if f == float64(int64(f)) {
			return strconv.FormatInt(int64(f), 10)
		}
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// withHint 把提示拼进 help 描述（描述为空时不留前导空格）。
func withHint(desc, hint string) string {
	if hint == "" {
		return desc
	}
	if desc == "" {
		return hint
	}
	return desc + " (" + hint + ")"
}

// enumViolation 校验入参是否落在插件声明的 enum 集合内（ADR-045）。
//
// 空 enum（未声明）不动——未声明即无约束，宿主不虚构可选值。数组入参逐元素
// 校验。返回第一条违规描述（空表示通过）。
func enumViolation(props, params map[string]any) string {
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		vals := enumValues(prop)
		if len(vals) == 0 {
			continue
		}
		v, present := params[name]
		if !present {
			continue
		}
		for _, s := range stringsOf(v) {
			if !hasCapStr(vals, s) {
				return fmt.Sprintf("--%s 取值 %q 不在声明的 enum 集合 [%s]",
					flagName(name), s, strings.Join(vals, " "))
			}
		}
	}
	return ""
}

// paramViolation 校验入参是否满足插件声明的参数契约（ADR-045 / ADR-074）。
// 集合与边界都由插件自述，宿主只做成员/区间判断——不发明取值、不设默认值。
func paramViolation(eff *capabilitySpec, params map[string]any) string {
	if msg := missingRequired(eff, params); msg != "" {
		return msg
	}
	if msg := arrayMinItems(eff.props, params); msg != "" {
		return msg
	}
	if msg := enumViolation(eff.props, params); msg != "" {
		return msg
	}
	return rangeViolation(eff.props, params)
}

// missingRequired 校验插件在 config_schemas 里声明的 required（ADR-119）。
//
// 为什么由宿主判：插件的 required 检查发生在 Connect 之后，后端不可达时
// "少传了参数"会被 TIMEOUT 抢先（实测：少给 --documents，回来的是"本次生效
// 超时 2s…"）。required 是**声明**里的事实（插件 manifest 或实例级声明，ADR-125），
// 宿主按声明判一遍不改写语义，
// 且参数错永远是 BAD_ARGUMENT、不依赖后端是否活着。
func missingRequired(eff *capabilitySpec, params map[string]any) string {
	keys := append([]string(nil), eff.required...)
	sort.Strings(keys)
	for _, key := range keys {
		v, ok := params[key]
		if !ok {
			return fmt.Sprintf("--%s 必须提供（插件声明为 required）", flagName(key))
		}
		// 给了空串等于没给内容：`--sql ''` 不是"合法的空 SQL"。
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			return fmt.Sprintf("--%s 不能为空（插件声明为 required）", flagName(key))
		}
	}
	return ""
}

// arrayMinItems 校验数组入参的 minItems（draft-07 标准关键字，ADR-119）。
//
// 为什么需要：`--documents '[]'` 与"不给 documents"是两件事，但都不是可执行的
// insert。插件把"非空"当 required 用（0.5.18 前），语义是对的、时机是错的；
// 现在由插件在 schema 里声明 minItems，宿主在拉起插件前判掉。
func arrayMinItems(props, params map[string]any) string {
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		if prop == nil {
			continue
		}
		raw, ok := prop["minItems"]
		if !ok {
			continue
		}
		min, ok := numberValue(raw)
		if !ok {
			continue
		}
		v, present := params[name]
		if !present {
			continue
		}
		items, isArr := v.([]any)
		if !isArr {
			continue
		}
		if float64(len(items)) < min {
			return fmt.Sprintf("--%s 至少要 %s 个元素（minItems 声明），收到 %d 个",
				flagName(name), scalarText(min), len(items))
		}
	}
	return ""
}

// rangeViolation 校验整数的 minimum/maximum（ADR-074）。
//
// 为什么必须由宿主拦：schema 声明了 `max_messages ∈ [1,1000]`，插件此前把
// 越界值**静默换成 10**——agent 传 5000 以为读了一大批，实际只读到 10 条，
// 且信封 ok:true。声明即承诺，越界就是调用方违约，必须让它看见。
// 用例：`--max-messages 0`、`--count 5000`、`--max-rows -1`。
func rangeViolation(props, params map[string]any) string {
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		if prop == nil {
			continue
		}
		min, hasMin := numberValue(prop["minimum"])
		max, hasMax := numberValue(prop["maximum"])
		if !hasMin && !hasMax {
			continue
		}
		v, present := params[name]
		if !present {
			continue
		}
		// 数组入参逐元素判定（标量会命中同一个 numberValue）。
		for _, f := range numericValues(v) {
			if (hasMin && f < min) || (hasMax && f > max) {
				return fmt.Sprintf("--%s 取值 %s 超出声明范围 [%s]",
					flagName(name), scalarText(f), rangeText(prop))
			}
		}
	}
	return ""
}

// numericValues 把标量或数组入参还原成数值切片；非数值项跳过——
// 类型不匹配由插件自己的反序列化报告，宿主不重复分类。
func numericValues(v any) []float64 {
	if f, ok := numberValue(v); ok {
		return []float64{f}
	}
	var out []float64
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if f, ok := numberValue(e); ok {
				out = append(out, f)
			}
		}
	case []int64:
		for _, e := range x {
			out = append(out, float64(e))
		}
	}
	return out
}

// numberValue 把 schema 里的数值或入参标量统一成 float64。
func numberValue(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// rangeText 渲染声明范围（缺一侧时用开区间写法）。
func rangeText(prop map[string]any) string {
	min, hasMin := numberValue(prop["minimum"])
	max, hasMax := numberValue(prop["maximum"])
	lo, hi := "-∞", "+∞"
	if hasMin {
		lo = scalarText(min)
	}
	if hasMax {
		hi = scalarText(max)
	}
	return lo + "," + hi
}

// stringsOf 把入参标量/数组统一成字符串切片（元素级比较用）。
func stringsOf(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			out = append(out, fmt.Sprint(e))
		}
		return out
	case []string:
		return x
	default:
		return []string{fmt.Sprint(v)}
	}
}

// arrayValues 按 schema 的 items.type 把命令行字符串还原为结构化数组元素。
//
// 元素类型不匹配时**报错而不是静默保留字符串**（§2.1 不静默降级）：声明
// `items: {type: integer}` 却传 "abc"，是调用方契约错误，必须让 agent 看见。
func arrayValues(raw []string, prop map[string]any) ([]any, error) {
	items, _ := prop["items"].(map[string]any)
	itemType, _ := items["type"].(string)
	out := make([]any, 0, len(raw))
	for _, s := range raw {
		switch itemType {
		case "integer":
			n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("数组元素 %q 不是 integer", s)
			}
			out = append(out, n)
		case "number":
			f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err != nil {
				return nil, fmt.Errorf("数组元素 %q 不是 number", s)
			}
			out = append(out, f)
		case "boolean":
			b, err := strconv.ParseBool(strings.TrimSpace(s))
			if err != nil {
				return nil, fmt.Errorf("数组元素 %q 不是 boolean", s)
			}
			out = append(out, b)
		default: // string / 未声明 items.type
			out = append(out, s)
		}
	}
	return out, nil
}

// argFail 是"调用方把 flag 用错"的统一信封（ADR-120）。
//
// 参数错只有两种修法：改这个值，或改这张表。所以三件东西固定：
// message 说错在哪；hint 指 expected.instance_flags（**本实例**认的那张）；
// expected.flags 是本命令完整命令面（含兄弟 flag，用来看归属）。
//
// 两个字段必须分开：只给全集时，agent 照表重试会再撞上"兄弟 flag"并被回以同一张表，
// 可能来回循环（用户 0.5.19 复测第 2 条）。
type argFailOpts struct{ given string }

func argFail(s *session, cmd *cobra.Command, eff *capabilitySpec, msg string, opt argFailOpts) *envelope.Envelope {
	expected := map[string]any{"flags": cmdFlags(cmd), "instance_flags": effFlagList(eff)}
	if opt.given != "" {
		expected["given"] = opt.given
	}
	return s.fail("BAD_ARGUMENT", msg).WithHint(
		"按本实例的 flag 表改调用：可用 flag 见 expected.instance_flags（完整命令面见 expected.flags，"+
			"帮助里的 [仅 …] 标记写的是归属）", expected)
}

// jsonTopName 把 x-loom-json-top 的取值翻成可读名（只用于拼错误文案）。
func jsonTopName(top string) string {
	switch top {
	case "array":
		return "数组"
	case "object":
		return "对象"
	}
	return top
}

// jsonTopKind 说清楚"顶层是什么"，让 agent 一眼看到差在哪（数组要的是 `[...]`）。
func jsonTopKind(v any) string {
	switch v.(type) {
	case []any:
		return "数组"
	case map[string]any:
		return "对象"
	case string:
		return "字符串"
	case float64, json.Number:
		return "数字"
	case bool:
		return "布尔"
	}
	return "null"
}

// jsonErrorText 用 Go 的解码器取"哪里不合法"原文，不改写。
func jsonErrorText(s string) string {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return err.Error()
	}
	return "不是合法 JSON"
}

// effFlagList 列出本实例实际声明了哪些入参 flag（kebab-case，形如 `--filter`）。
//
// 只服务于 expected.instance_flags：全集（expected.flags）是命令面并集，照它重试
// 会撞上兄弟 flag；这张表才是"这个实例真正收的入参"。格式与全集一致（带 `--`），
// 否则 agent 得为两个字写两套解析（ADR-120）。
func effFlagList(eff *capabilitySpec) []string {
	if eff == nil {
		return nil
	}
	names := make([]string, 0, len(eff.props))
	for k := range eff.props {
		names = append(names, "--"+flagName(k))
	}
	sort.Strings(names)
	return names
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

	// 本次实例所属插件的**精确声明**：同能力多插件时，命令面 flag 是并集，
	// 但边界 / enum / 出参对账必须用该插件自己的声明（见 capabilitySpec.siblings）。
	eff := spec.forInstance(s.inst.Plugin)

	params := map[string]any{}
	for name, propAny := range spec.props {
		prop, _ := propAny.(map[string]any)
		flagType, _ := prop["type"].(string)
		fl := flagName(name) // flag 名是 kebab-case；params 键是 schema 键名（snake_case）
		// 兄弟插件声明的入参，本插件没声明：未显式给出就不下发（不往目标系统塞
		// 无意义键）；显式给出则 fail-closed 报错——用户表达了意图，宿主不能
		// 静默丢掉（§2.1「不静默忽略」，也是「不做能力天花板」的另一面）。
		if _, declared := eff.props[name]; !declared {
			if cmd.Flags().Changed(fl) {
				// message 说"这参数不归我"，expected.instance_flags 说"我收哪些"，
				// expected.flags 说"命令面长什么样、谁收它"（ADR-118/120）。
				envelope.Emit(argFail(s, cmd, eff,
					"--"+fl+" 未由插件 "+s.inst.Plugin+" 声明（该参数属于同一能力的兄弟插件）",
					argFailOpts{given: "--" + fl}))
				return nil
			}
			continue
		}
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
		case "array":
			if cmd.Flags().Changed(fl) {
				// `--documents=` / `--documents ''` 与 `--documents '[]'` 在 pflag 里
				// 都变成"零个元素"，两者意图却相反：前者是"给了个空的"，后者是
				// "明确要空数组"（空管道 = 全表，合法）。展开后已无从区分，只能从
				// 原始参数形态上看（ADR-119）。
				if explicitEmptyValue(fl) {
					envelope.Emit(argFail(s, cmd, eff, emptyArrayMsg(fl, prop), argFailOpts{given: "--" + fl}))
					return nil
				}
				var raw []string
				if jsonElementArray(prop) {
					raw, _ = cmd.Flags().GetStringArray(fl)
					expanded, err := expandJSONArrayFlag(raw)
					if err != nil {
						envelope.Emit(argFail(s, cmd, eff,
							"--"+fl+": "+err.Error(), argFailOpts{given: "--" + fl}))
						return nil
					}
					raw = expanded
				} else {
					raw, _ = cmd.Flags().GetStringSlice(fl)
				}
				vs, err := arrayValues(raw, prop)
				if err != nil {
					envelope.Emit(argFail(s, cmd, eff,
						"--"+fl+": "+err.Error(), argFailOpts{given: "--" + fl}))
					return nil
				}
				// 空元素是"给了但没内容"，不是"没给"：StringArray 里 `--x ''`
				// 会变成一个空串元素，落到插件里要么被当数据、要么报一句与这里
				// 无关的话（ADR-119）。要表达空数组请写 []，两种"空"分开说。
				for _, e := range raw {
					if strings.TrimSpace(e) == "" {
						envelope.Emit(argFail(s, cmd, eff, emptyArrayMsg(fl, prop),
							argFailOpts{given: "--" + fl}))
						return nil
					}
				}
				params[name] = vs
			}
		case "object":
			raw, _ := cmd.Flags().GetString(fl)
			// 显式空值不等于"没给"（ADR-122）：`--filter ''` 此前被当成没传，读路径直接
			// 返回全表；而 `--filter ' '` 反而被拒——同样是"给了个空的"，两副处置。
			// 无条件请显式写 {}，这样调用方写下的东西和他想做的事对得上。
			if strings.TrimSpace(raw) == "" {
				if cmd.Flags().Changed(fl) {
					envelope.Emit(argFail(s, cmd, eff,
						"--"+fl+": 不能为空；无条件请显式写 {}", argFailOpts{given: "--" + fl}))
					return nil
				}
				break
			}
			var v any
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				envelope.Emit(argFail(s, cmd, eff,
					"--"+fl+" 不是合法 JSON: "+err.Error(), argFailOpts{given: "--" + fl}))
				return nil
			}
			// 顶层类型按 schema 判（ADR-120）：声明是 object 的入参，`[]`/`5`/`null`
			// 都不是它。此前它们被原样交给驱动——filter `[]` 被当"无条件"读出全表，
			// `5` 由驱动报一句带 BSON 类型名的 GENERIC，等于让"参数错"变成"结果错"
			// 或"后端错"。null 也拒：无条件过滤请显式写 {}。
			if _, isObj := v.(map[string]any); !isObj {
				envelope.Emit(argFail(s, cmd, eff,
					fmt.Sprintf("--%s 必须是 JSON 对象（schema 声明 type=object）；无条件时请显式写 {}",
						fl), argFailOpts{given: "--" + fl}))
				return nil
			}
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
		// 声明为 JSON 文本的字符串入参，语法与**顶层类型**都在宿主先判（ADR-120/121）：
		// `--params notjson` 此前要等插件连上库才报（233ms），`--params '{}'` 更晚
		// （VM 62ms / Windows 184ms），死库还会变成 CONNECT_FAILED——同一个"参数写坏了"
		// 被后端是否可达左右。插件仍自己解析（不改写输入）。
		if media, _ := prop["contentMediaType"].(string); media == "application/json" {
			if s2, isStr := params[name].(string); isStr && strings.TrimSpace(s2) != "" {
				if !json.Valid([]byte(s2)) {
					envelope.Emit(argFail(s, cmd, eff,
						fmt.Sprintf("--%s 不是合法 JSON：%s", fl, jsonErrorText(s2)),
						argFailOpts{given: "--" + fl}))
					return nil
				}
				// 顶层类型由插件自述（`x-loom-json-top`），宿主只照声明核对（ADR-122）。
				// params 在 schema 里是 type=string（承载 JSON 文本），光看 type 判不出
				// "这段文本该是什么形状"；插件写下来，宿主才敢在拉起插件之前拒。
				if top, _ := prop["x-loom-json-top"].(string); top != "" {
					var v any
					_ = json.Unmarshal([]byte(s2), &v)
					want := false
					switch top {
					case "array":
						_, want = v.([]any)
					case "object":
						_, want = v.(map[string]any)
					}
					if !want {
						envelope.Emit(argFail(s, cmd, eff,
							fmt.Sprintf("--%s 必须是 JSON %s（插件声明 x-loom-json-top=%s）：收到的顶层是%s",
								fl, jsonTopName(top), top, jsonTopKind(v)),
							argFailOpts{given: "--" + fl}))
						return nil
					}
				}
			}
		}
	}

	// 入参契约校验（ADR-045 / ADR-074 / ADR-119）：required、enum、minItems、
	// 整数区间都由插件在 config_schemas 里自述，宿主只做成员/存在/数量判断
	// （不解释语义、不设默认值）。**必须发生在拉起插件之前**：走到插件里再判，
	// 后端不可达时同一句"少传了参数"会被 TIMEOUT 抢先，agent 会去调大 --timeout。
	if msg := paramViolation(eff, params); msg != "" {
		// 参数错的修法只有一种：按本实例的 flag 表改调用（ADR-119/120）。
		envelope.Emit(argFail(s, cmd, eff, msg, argFailOpts{}))
		return nil
	}

	// 声明式边界（ADR-043/045）：插件在 manifest.boundaries 声明"哪个能力、哪个参数、
	// 来源哪个 root"。宿主只做机制——pathroot 归一化 + 越界判定，不再有
	// `if spec.kind == "file"`。file 只是当前唯一这么声明的插件。
	for _, b := range eff.boundaries {
		if fail := eff.enforceBoundary(s, b, params); fail != nil {
			envelope.Emit(fail)
			return nil
		}
	}

	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}

	write := eff.isWrite()
	env := s.runInvoke(params, write, capabilityDetail(spec.capability, params))
	// 插件自述的运行期告警（result.warnings）由宿主提升到信封 warnings 并从 result
	// 摘除（ADR-090）。否则：① 告警会随 result 一起被当成业务数据，agent 多半不看；
	// ② output_schemas 没声明这个键，每次调用都会多一条"未声明键"噪音。
	// 只认字符串数组，其它形状原样留在 result 里（不猜）。
	liftResultWarnings(env)
	// 出参对账（docs/10 §3.3）：成功时把真实 result 与 manifest 的 output_schemas
	// 比一遍。不一致只进 warnings（不改 exit_code、不拦截结果）——真实结果才是权威，
	// 声明漂移要修声明。这让「声明与实现不一致」在每次真实调用时自己暴露。
	if env.OK {
		if ws := schemacheck.Check(eff.output, env.Result); len(ws) > 0 {
			env.Warnings = append(env.Warnings, ws...)
		}
	}
	envelope.Emit(env)
	return nil
}

// liftResultWarnings 把 result.warnings（字符串数组）搬到信封 warnings。
//
// 这是插件与宿主之间唯一"带外"通道：信封的 warnings 原本只有宿主能写（出参对账），
// 插件想告诉 agent "结果被截断了/上游给了半份数据"就只能塞进 result，而 result 是
// 业务数据，agent 没有理由去翻。约定：插件在 result 里放 `warnings: [string]`，
// 宿主提升后从 result 删除；形状不对（不是数组）时原样保留，不静默改写。
func liftResultWarnings(env *envelope.Envelope) {
	if env == nil || !env.OK || env.Result == nil {
		return
	}
	m, ok := env.Result.(map[string]any)
	if !ok {
		return
	}
	raw, present := m["warnings"]
	if !present {
		return
	}
	items, ok := raw.([]string)
	if !ok {
		list, ok2 := raw.([]any)
		if !ok2 {
			return
		}
		for _, v := range list {
			if s, ok3 := v.(string); ok3 {
				items = append(items, s)
			} else {
				return // 非纯字符串数组：原样留着，别猜
			}
		}
	}
	if len(items) == 0 {
		delete(m, "warnings")
		return
	}
	env.Warnings = append(env.Warnings, items...)
	delete(m, "warnings")
}

// enforceBoundary 按插件声明的边界参数做 root 归一化（越界 → PATH_VIOLATION）。
//
// 参数缺失即不判定（该次调用没触碰路径，例如 file.list 的 path 可空）。
//
// 边界参数可以是**数组**（ADR-045）：批量路径（S3 多 key、批量上传/删除）逐元素
// 归一化，任一越界即拒绝整次调用——边界语义是"整批都必须在 root 内"，不做部分放行。
func (spec *capabilitySpec) enforceBoundary(s *session, b *registry.Boundary, params map[string]any) *envelope.Envelope {
	v, present := params[b.Param]
	if !present || v == nil {
		// 边界参数是该能力的**必填入参**却缺失 → 调用方契约错误，fail-closed。
		// 非必填（如 file.list 的 path 可空）才允许跳过判定。
		if hasCapStr(spec.required, b.Param) {
			return s.fail("BAD_ARGUMENT", b.Param+" 不能为空")
		}
		return nil
	}
	if p, isStr := v.(string); isStr && p == "" {
		if hasCapStr(spec.required, b.Param) {
			return s.fail("BAD_ARGUMENT", b.Param+" 不能为空")
		}
		return nil
	}

	normed, code, msg := normalizeBoundary(s.inst.Root, v)
	if code != "" {
		s.auditLog(audit.EventBoundaryDeny, b.Param+"="+fmt.Sprint(v)+" "+msg)
		return s.fail(code, msg)
	}
	params[b.Param] = normed
	return nil
}

// normalizeBoundary 归一化边界参数值并判定越界（ADR-043/045）。
//
// 字符串 → 归一化后的字符串；数组 → 逐元素归一化后的数组。code 为空表示通过。
func normalizeBoundary(root string, v any) (norm any, code, msg string) {
	one := func(s string) (string, error) { return pathroot.Within(root, s) }

	switch x := v.(type) {
	case string:
		p, err := one(x)
		if err != nil {
			return nil, typesCode(err), typesMsg(err)
		}
		return p, "", ""
	case []string:
		out := make([]any, 0, len(x))
		for _, e := range x {
			p, err := one(e)
			if err != nil {
				return nil, typesCode(err), typesMsg(err)
			}
			out = append(out, p)
		}
		return out, "", ""
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, "BAD_ARGUMENT", "数组元素必须是路径字符串，收到 " + fmt.Sprint(e)
			}
			p, err := one(s)
			if err != nil {
				return nil, typesCode(err), typesMsg(err)
			}
			out = append(out, p)
		}
		return out, "", ""
	default:
		return nil, "BAD_ARGUMENT", "必须是路径字符串或路径数组"
	}
}

// isWrite 判定该能力是否记写审计（ADR-043）。
//
// 优先用插件显式声明（write_capabilities）；插件未声明时回退后缀启发式，
// 只为兼容尚未声明该字段的旧插件——新插件一律显式声明，避免命名自由导致
// 审计漏记（如 mq.send 不含 .publish 后缀）。
func (spec *capabilitySpec) isWrite() bool {
	if spec.writeKnown {
		return spec.write
	}
	return isWriteCapability(spec.capability)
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

// hasCapStr 成员判断（manifest 能力列表扫描足够；列表通常 < 10 项）。
func hasCapStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// payloadKeys 是"值是数据、不是意图"的入参键：审计只记长度，不记原值（05 §3.3）。
// 为什么按键名而不按取值形态：`params=["abc123"]` 里 abc123 是不是密钥，宿主无法判断；
// 而 audit 层的 sanitize 只能认 `sk-`/`password=`/Bearer/JWT 这些**形态**，认不出的就明文落盘。
// 宁可少记一点取证信息，也不把任意凭据写进一个会被收集/上传的文件。
// 清单刻意很小且只增不改语义：多一个键 = 多一条"这个键的值不进审计"的承诺。
var payloadKeys = map[string]bool{
	"params":    true, // SQL 绑定参数（值侧全是数据）
	"documents": true, // mongo insert 文档
	"update":    true, // mongo update 文档
	"value":     true, // cache/mq 的载荷
	"content":   true, // file write 的内容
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
		v := fmt.Sprint(params[k])
		if payloadKeys[k] {
			parts = append(parts, fmt.Sprintf("%s=<payload %d bytes>", k, len([]byte(v))))
			continue
		}
		parts = append(parts, k+"="+v)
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
