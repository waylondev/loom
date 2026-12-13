// Package config 定义宿主配置文件结构（02 §4 权威）。
// ~/.loom/config.yaml（或 --config 覆盖）。
package config

import (
	"errors"
	"fmt"
	"os"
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
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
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

// checkOneInstance 校验单个实例体的键。idHint 仅用于映射形态的报错定位。
func checkOneInstance(node *yaml.Node, idHint string) error {
	if node.Kind != yaml.MappingNode {
		return nil // 非映射体交给解码报错
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		switch key {
		case "id", "plugin", "config", "credentials", "root":
		default:
			where := "instance"
			if idHint != "" {
				where = fmt.Sprintf("instance %q", idHint)
			}
			return fmt.Errorf("%s: 未知键 %q（只认 id / plugin / config / credentials / root）；拼错的键不会被静默忽略", where, key)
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
