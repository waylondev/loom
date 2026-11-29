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
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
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
	}
	return nil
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
		if validKindSegment(driver) {
			return driver, driver, nil
		}
		return "", "", fmt.Errorf("plugin ref %q: missing kind", ref)
	}
	if !validKindSegment(kind) {
		return "", "", fmt.Errorf("plugin ref %q: invalid kind %q (need [a-z0-9._-], non-empty)", ref, kind)
	}
	return kind, driver, nil
}

// validKindSegment 校验 kind 段合法：非空且仅 [a-z0-9._-]。
//
// ADR-041（元驱动）：kind 不再是宿主枚举的白名单（db/mq/file/cache/echo），
// 而是插件自述的任意合法段名。宿主命令面从 manifest 动态生成，不再维护
// 「已知 kind」清单——新 kind 只需插件声明，宿主零改动。
func validKindSegment(k string) bool {
	if k == "" {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
