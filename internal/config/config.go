// Package config 定义宿主配置文件结构（02 §4 权威）。
// ~/.loom/config.yaml（或 --config 覆盖）。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// File 是宿主配置文件顶层结构。
//
// 02 §4 的样例用**映射**形态（`instances: {prod-pg: {...}}`），早期实现只认
// **数组**形态（`instances: [{id: prod-pg, ...}]`）。两种形态都由
// File.UnmarshalYAML 归一化为同一切片，避免"照文档写配置反而起不来"。
type File struct {
	// Version 配置文件格式版本。
	Version int `yaml:"version"`

	// Instances 是全部实例定义（02 §4：plugin:instance 唯一）。
	Instances []Instance `yaml:"instances"`
}

// UnmarshalYAML 归一化 02 §4 的映射形态与数组形态（二者等价）。
func (f *File) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Version   int       `yaml:"version"`
		Instances yaml.Node `yaml:"instances"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	f.Version = raw.Version
	f.Instances = nil

	switch raw.Instances.Kind {
	case 0:
		return nil
	case yaml.SequenceNode:
		var list []Instance
		if err := raw.Instances.Decode(&list); err != nil {
			return err
		}
		f.Instances = list
		return nil
	case yaml.MappingNode:
		// 映射形态：键即实例 id，值省略 id 字段
		out := make([]Instance, 0, len(raw.Instances.Content)/2)
		for i := 0; i+1 < len(raw.Instances.Content); i += 2 {
			id := raw.Instances.Content[i].Value
			var inst Instance
			if err := raw.Instances.Content[i+1].Decode(&inst); err != nil {
				return fmt.Errorf("instance %q: %w", id, err)
			}
			if inst.ID == "" {
				inst.ID = id
			}
			out = append(out, inst)
		}
		f.Instances = out
		return nil
	default:
		return fmt.Errorf("instances must be a list or a map keyed by instance id")
	}
}

// Instance 是单个实例定义（02 §4 权威）。
// 每个实例：一个 plugin（kind:driver）+ 一份参数 + 命名凭据来源。
type Instance struct {
	// ID 全局唯一实例标识（命令里 `--instance <id>`；插件内路由键）。
	ID string `yaml:"id"`

	// Plugin 是插件引用，形如 "db:postgres"、"file:sftp"、":echo"（echo 测试 kind）。
	// 语义：kind:driver；kind 必须 ∈ {db,mq,file}；echo 仅测试。
	Plugin string `yaml:"plugin"`

	// Config 是插件侧连接/能力参数（随 DSN 组装；含 SQL 位置描述符）。
	Config map[string]any `yaml:"config"`

	// Credentials 是命名凭据引用（env:/file:/keyring:，05 §3 权威）。
	Credentials map[string]string `yaml:"credentials"`

	// Root 是 file 类实例的工作根（声明式边界：越界 → PATH_VIOLATION，05 §2）。
	Root string `yaml:"root,omitempty"`

	// Capabilities 是**实例级能力声明**（ADR-125）：除插件 manifest 自述的能力之外，
	// 本实例额外对外提供的能力，键为能力名（`<kind>.<name>`），值为入参/出参声明。
	//
	// 为什么能力要有第二处来源：spec 驱动的驱动（OpenAPI/Swagger、WSDL、GraphQL SDL…）
	// 的能力集合由**一份文档**决定，operation 多达成百上千——为每份 API 编一个插件
	// 二进制（= 生成代码）会把"接入一个业务系统"变成"发布一个插件"。把声明下沉到这里，
	// 能力仍然是**数据**（ADR-041 元驱动），宿主仍然只认"能力名 + 声明"，一份 spec
	// 就能长出一棵命令树。
	//
	// 这不是授权层（§1.1）：声明只说明"这个实例自称能做什么"，能不能做仍由目标系统决定；
	// 插件未实现的能力在调用时是 SERVICE_NOT_AVAILABLE(4)，不是"被拒绝"。
	Capabilities map[string]CapabilityDecl `yaml:"capabilities,omitempty"`

	// CapabilitiesFile 是能力声明的**外部文件**（与 Capabilities 二选一）：
	// 内容形如 `capabilities: {...}`，路径相对 config 文件所在目录解析。
	//
	// 存在的理由：spec 驱动的声明是**生成物**（operation 几十上百条，逐条手写既不可能
	// 也不该）。让生成器写独立文件、config 里只留一行引用，用户手写的 config 就不会
	// 被工具重写（注释、顺序、排版全部保留）。同一实例同时给两者 → 解析期报错：
	// 两份声明谁是事实源不能靠猜。
	CapabilitiesFile string `yaml:"capabilities_file,omitempty"`
}

// CapabilityDecl 是一条实例级能力声明（ADR-125）。
//
// 字段刻意只到"入参/出参/是否写"——**不含任何协议语义**：宿主不知道 operation、
// method、path 是什么，那些属于插件与它的 spec 文件（放在 instance.config 里，
// 宿主原样透传）。宿主只做三件事：把 input.properties 变成 flag、把 input.required
// 变成必填校验、把 output 变成 `loom schema` 的 output 与运行期出参对账。
type CapabilityDecl struct {
	// Input 是入参 JSON Schema（draft-07，与 manifest 的 config_schemas 同形）。
	Input map[string]any `yaml:"input,omitempty"`

	// Output 是出参 JSON Schema（draft-07，与 manifest 的 output_schemas 同形）。
	Output map[string]any `yaml:"output,omitempty"`

	// Write 声明该能力走写路径（写审计触发点②，与 manifest 的 write_capabilities 同义）。
	// 不写 → 走能力名后缀启发式（ADR-043 的兼容期口径）。
	Write bool `yaml:"write,omitempty"`

	// Description 是这条能力的一句话说明（ADR-136）。它只进 help 与 `loom schema`，
	// 不参与任何判定——宿主"不认识协议"的边界不因多一个展示字段而松动。
	Description string `yaml:"description,omitempty"`

	// Deprecated 表示上游（spec / 描述符）已把该能力标为废弃。宿主不隐藏它：
	// 隐藏等于替调用方做取舍；标注让"我还该不该用"成为有信息的选择。
	Deprecated bool `yaml:"deprecated,omitempty"`
}

// Load 读取并解析 config 文件。
//
// 未知键**报错而不是静默忽略**（ADR-110 D-07）：写了 `path:` 却当成 `root:` 用、
// 或把 `credential:` 拼错成 `credentials` 以外的词，配置看起来生效、调用时才炸在
// 别处（"dsn 必须提供"），根因和现象隔着两层。config 是声明面，声明错就该在
// 解析期 fail-closed。逐实例的 `config:` 内容由驱动自述，这里不校验。
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := checkKnownKeys(&doc); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	var f File
	if err := doc.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := f.loadCapabilityFiles(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// loadCapabilityFiles 把 `capabilities_file` 的内容读进 Capabilities（ADR-125）。
//
// 相对路径按 **config 文件所在目录**解析（不是进程当前目录）：配置文件与它引用的
// 生成物是同一份材料，理应一起移动，而不是取决于 agent 从哪个目录敲命令。
// 读不到 / 解析不了 → 直接报错（声明面 fail-closed，不做"没有就当空"的降级）。
func (f *File) loadCapabilityFiles(configDir string) error {
	for i := range f.Instances {
		inst := &f.Instances[i]
		if inst.CapabilitiesFile == "" {
			continue
		}
		if len(inst.Capabilities) > 0 {
			return fmt.Errorf("instance %q: capabilities 与 capabilities_file 只能二选一（谁是事实源不能靠猜）", inst.ID)
		}
		p := inst.CapabilitiesFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(configDir, p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("instance %q: 读 capabilities_file %s: %w", inst.ID, p, err)
		}
		var doc struct {
			Capabilities map[string]CapabilityDecl `yaml:"capabilities"`
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("instance %q: 解析 capabilities_file %s: %w", inst.ID, p, err)
		}
		// capabilities_file 与本文件内联的 capabilities 是同一件东西的两个存放位置，
		// 所以键校验也必须是同一份规则（否则拼错只在"内联"这条路上被抓住）。
		var node yaml.Node
		if err := yaml.Unmarshal(b, &node); err == nil {
			if len(node.Content) > 0 {
				if root := node.Content[0]; root.Kind == yaml.MappingNode {
					for k := 0; k+1 < len(root.Content); k += 2 {
						if root.Content[k].Value == "capabilities" {
							if cerr := checkCapabilityKeys(nil, *root.Content[k+1],
								fmt.Sprintf("instance %q: capabilities_file %s", inst.ID, p)); cerr != nil {
								return cerr
							}
						}
					}
				}
			}
		}
		inst.Capabilities = doc.Capabilities
	}
	return nil
}

// checkKnownKeys 校验顶层键与实例键（File/Instance 的全部 yaml 字段）。
//
// 用节点遍历而不是 struct 的 KnownFields：File/Instance 都有自定义
// UnmarshalYAML（映射/数组两种形态归一化），KnownFields 不会穿透进去。
func checkKnownKeys(doc *yaml.Node) error {
	node := doc
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return nil
		}
		node = node.Content[0]
	}
	if node.Kind != yaml.MappingNode {
		return nil // 交给后续解码报"配置必须是映射"
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, val := node.Content[i].Value, node.Content[i+1]
		switch key {
		case "version":
		case "instances":
			if err := checkInstanceKeys(val); err != nil {
				return err
			}
		default:
			return fmt.Errorf("未知顶层键 %q（只认 version / instances）；拼错的键不会被静默忽略", key)
		}
	}
	return nil
}

// checkInstanceKeys 校验每个实例的键（数组与映射两种形态都覆盖）。
func checkInstanceKeys(node *yaml.Node) error {
	switch node.Kind {
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if err := checkOneInstance(item, ""); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		// 映射形态：键是实例 id，值是实例体。
		for i := 0; i+1 < len(node.Content); i += 2 {
			if err := checkOneInstance(node.Content[i+1], node.Content[i].Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// capKnownKeys 是能力声明允许的键（ADR-136 起含 description / deprecated）。
//
// 为什么能力级也要 fail-closed：`deprected: true` 这种拼写会被静默忽略——命令照常出现、
// 只是永远不带"已废弃"标记，而写的人以为标上了。与 ADR-110 D-07 的实例级键同一条理由：
// 声明面写错就在解析期报，不要留到"为什么 help 里没有"这种问题上去猜。
var capKnownKeys = map[string]bool{
	"input": true, "output": true, "write": true,
	"description": true, "deprecated": true,
}

// checkCapabilityKeys 校验 capabilities 里每条能力声明的键（内联与 capabilities_file 两条路径
// 都过这里：它们最终落在同一个 map 上，校验也就只写一份）。
func checkCapabilityKeys(caps map[string]CapabilityDecl, raw yaml.Node, where string) error {
	if raw.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(raw.Content); i += 2 {
		body := raw.Content[i+1]
		if body.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(body.Content); j += 2 {
			k := body.Content[j].Value
			if !capKnownKeys[k] {
				return fmt.Errorf("%s: 能力 %q 有未知键 %q（只认 input / output / write / description / deprecated）；拼错的键不会被静默忽略",
					where, raw.Content[i].Value, k)
			}
		}
	}
	return nil
}

// checkOneInstance 校验单个实例体的键。idHint 仅用于映射形态的报错定位。
func checkOneInstance(node *yaml.Node, idHint string) error {
	if node.Kind != yaml.MappingNode {
		return nil // 非映射体交给解码报错
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, val := node.Content[i].Value, node.Content[i+1]
		switch key {
		case "capabilities":
			where := "instance"
			if idHint != "" {
				where = fmt.Sprintf("instance %q", idHint)
			}
			if err := checkCapabilityKeys(nil, *val, where); err != nil {
				return err
			}
		case "id", "plugin", "config", "credentials", "root", "capabilities_file":
		default:
			where := "instance"
			if idHint != "" {
				where = fmt.Sprintf("instance %q", idHint)
			}
			return fmt.Errorf("%s: 未知键 %q（只认 id / plugin / config / credentials / root / capabilities / capabilities_file）；拼错的键不会被静默忽略", where, key)
		}
	}
	return nil
}

// Validate 校验配置一致性：实例 id 唯一、plugin 引用格式合法。
func (f *File) Validate() error {
	if f.Version == 0 {
		// 缺省 version=1
		f.Version = 1
	}
	seen := map[string]bool{}
	for i := range f.Instances {
		inst := &f.Instances[i]
		if inst.ID == "" {
			return errors.New("instance id must not be empty")
		}
		if seen[inst.ID] {
			return fmt.Errorf("duplicate instance id %q", inst.ID)
		}
		seen[inst.ID] = true
		if _, _, err := ParsePluginRef(inst.Plugin); err != nil {
			return fmt.Errorf("instance %q: %w", inst.ID, err)
		}
		if err := validateDeclaredCapabilities(inst); err != nil {
			return err
		}
		// root 的权威位置是 instance 的 config 字段（02 §4 样例、04 §4.3「instance
		// config 字段」、05 §1.7）。顶层 root 是历史写法，仍接受；两种等价，
		// 空白串一律视为"未配置"，由 pathroot 走 fail-closed。
		if inst.Root == "" {
			if v, ok := inst.Config["root"].(string); ok {
				inst.Root = v
			}
		}
		if strings.TrimSpace(inst.Root) == "" {
			inst.Root = ""
		}
		// ${VAR} 展开（ADR-105）：只认显式写法 `${NAME}`，未定义即 CONFIG_INVALID。
		// 不做"展开失败就留原样"的降级——那正是"变量名被当成路径、静默造出一个
		// 空库、`SELECT 1` 还全绿"的来源。`$NAME` / 单独的 `$` 不展开（SQL 里
		// 常出现 `$1`、`$$`，误吞比不展开更贵）。
		if err := expandInstanceEnv(inst); err != nil {
			return fmt.Errorf("instance %q: %w", inst.ID, err)
		}
	}
	return nil
}

// validateDeclaredCapabilities 校验实例级能力声明（ADR-125）。
//
// 只校验**形状**，不校验"该不该有"：能力名必须是本实例 kind 下的名字
// （`<kind>.<name>`，与 manifest 同一命名规则），input 若给就必须是 object schema。
// 声明了但插件没实现 → 运行时 SERVICE_NOT_AVAILABLE(4)，不是解析期错误：
// 声明面是"我声称能做什么"，实现是否跟上由调用时的结果说话（I6）。
func validateDeclaredCapabilities(inst *Instance) error {
	if len(inst.Capabilities) == 0 {
		return nil
	}
	kind, _, err := ParsePluginRef(inst.Plugin)
	if err != nil {
		return fmt.Errorf("instance %q: %w", inst.ID, err)
	}
	for name, decl := range inst.Capabilities {
		gotKind, leaf, ok := strings.Cut(name, ".")
		if !ok || gotKind != kind || leaf == "" {
			return fmt.Errorf("instance %q: 能力名 %q 必须是 %q 形态（前缀与实例的 kind 一致）",
				inst.ID, name, kind+".<name>")
		}
		if !validCapLeaf(leaf) {
			return fmt.Errorf("instance %q: 能力名 %q 的后半段只允许 [a-z0-9_-]（与 registry.validCapability 同一字符集）",
				inst.ID, name)
		}
		if decl.Input != nil {
			if t, _ := decl.Input["type"].(string); t != "object" {
				return fmt.Errorf("instance %q: 能力 %q 的 input 必须是 object schema（拿到 type=%v）",
					inst.ID, name, decl.Input["type"])
			}
		}
	}
	return nil
}

// validCapLeaf 判断能力名后半段是否合法。
//
// 与 registry.validCapability 同一字符集（`[a-z0-9_-]`）：两处各写一份是因为 config
// 不能反向依赖 registry（依赖方向只有 宿主→SDK、插件→SDK，registry 属于宿主但
// config 在它下层）。字符集漂移由一致性测试盯住（TestDeclaredCapabilityCharset）。
func validCapLeaf(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' && r != '-' {
			return false
		}
	}
	return s != ""
}

// expandInstanceEnv 对实例的可变文本字段做 `${VAR}` 展开。
func expandInstanceEnv(inst *Instance) error {
	if inst.Root != "" {
		root, err := expandEnvRefs(inst.Root)
		if err != nil {
			return err
		}
		inst.Root = root
	}
	for k, v := range inst.Config {
		nv, err := expandAny(v)
		if err != nil {
			return fmt.Errorf("config.%s: %w", k, err)
		}
		inst.Config[k] = nv
	}
	for k, v := range inst.Credentials {
		nv, err := expandEnvRefs(v)
		if err != nil {
			return fmt.Errorf("credentials.%s: %w", k, err)
		}
		inst.Credentials[k] = nv
	}
	return nil
}

// expandAny 递归展开 map/slice 里的字符串。
func expandAny(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return expandEnvRefs(t)
	case map[string]any:
		for k, sub := range t {
			nv, err := expandAny(sub)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			t[k] = nv
		}
		return t, nil
	case []any:
		for i, sub := range t {
			nv, err := expandAny(sub)
			if err != nil {
				return nil, err
			}
			t[i] = nv
		}
		return t, nil
	default:
		return v, nil
	}
}

// expandEnvRefs 展开字符串里的 `${NAME}`（fail-closed：未定义即报错并点名变量）。
//
// 为什么只认 `${NAME}`：这是 12-factor / compose / GH Actions 的通用写法，
// 与 SQL 里的 `$1`、PG 的 `$$`、Redis 的 `$` 前缀都不冲突。
func expandEnvRefs(s string) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("未闭合的 ${（值 %q）：环境变量引用必须写成 ${NAME}", s)
			}
			name := s[i+2 : i+2+end]
			if name == "" {
				return "", fmt.Errorf("空的 ${}（值 %q）：环境变量引用必须写成 ${NAME}", s)
			}
			val, ok := os.LookupEnv(name)
			if !ok {
				return "", fmt.Errorf("环境变量 %s 未定义（值里的 ${%s} 无法展开）；先 export %s，或改用 credentials: env:%s", name, name, name, name)
			}
			b.WriteString(val)
			i += 2 + end + 1
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), nil
}

// ParsePluginRef 解析插件引用，两种写法等价（02 §4 与 04 §2 的命名同源）：
//
//	db:postgres   冒号形态（kind:driver）
//	db-postgres   裸写形态（= 插件二进制名去掉 loom-plugin- 前缀；kind 取首个 '-' 前）
//	:echo         省略 kind（仅当 driver 本身是合法 kind，测试专用）
//
// 返回的 kind **恒非空**：调用方（session）靠它比对命令 kind，
// 因此不允许"kind 留空由调用方推断"的中间态。
func ParsePluginRef(ref string) (kind, driver string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", errors.New("plugin ref must not be empty")
	}
	if i := strings.IndexByte(ref, ':'); i >= 0 {
		kind, driver = ref[:i], ref[i+1:]
	} else if i := strings.IndexByte(ref, '-'); i > 0 {
		kind, driver = ref[:i], ref[i+1:]
	} else {
		return "", "", fmt.Errorf("plugin ref %q: want kind:driver or kind-driver (e.g. db:postgres / db-postgres)", ref)
	}
	if driver == "" {
		return "", "", fmt.Errorf("plugin ref %q: missing driver", ref)
	}
	if kind == "" {
		// ":echo" → kind 由 driver 推断（仅限 driver 本身就是合法 kind 段的写法）
		if ValidKind(driver) {
			return driver, driver, nil
		}
		return "", "", fmt.Errorf("plugin ref %q: missing kind", ref)
	}
	if !ValidKind(kind) {
		return "", "", fmt.Errorf("plugin ref %q: invalid kind %q (need [a-z0-9_-], non-empty)", ref, kind)
	}
	return kind, driver, nil
}

// ValidKind 校验 kind 段合法：首字符小写字母，其余 [a-z0-9_-]（不含 '.'——kind 是
// 命令面的一级命名空间段，'.' 留给能力名 <kind>.<name>；kind 直接成为 cobra
// 子命令名，因此不允许以数字或 '-' 开头）。
//
// ADR-041/ADR-043（元驱动 + 一切皆插件）：kind 不是宿主枚举的白名单
// （db/mq/file/cache/echo），而是插件自述的任意合法段名。宿主命令面从 manifest
// 动态生成，不再维护「已知 kind」清单——新 kind 只需插件声明，宿主零改动。
// 这是全仓唯一一份 kind 段名规则：命令面解析、二进制名解析、plugin init/build
// 校验都调它（DRY：一份事实一个来源）。
func ValidKind(k string) bool {
	if k == "" || !(k[0] >= 'a' && k[0] <= 'z') {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
