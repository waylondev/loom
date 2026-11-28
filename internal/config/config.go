// Package config 定义宿主配置文件结构（02 §4 权威）。
// ~/.loom/config.yaml（或 --config 覆盖）。
package config

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// File 是宿主配置文件顶层结构。
type File struct {
	// Version 配置文件格式版本。
	Version int `yaml:"version"`

	// Instances 是全部实例定义（02 §4：plugin:instance 唯一）。
	Instances []Instance `yaml:"instances"`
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

	// Root 是 file 类实例的工作根（路径越界守卫，05 §1.7）。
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
	for _, inst := range f.Instances {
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
	}
	return nil
}

// ParsePluginRef 解析 "kind:driver" 引用。kind 缺省时取 ":driver" → kind 由 driver 推断。
func ParsePluginRef(ref string) (kind, driver string, err error) {
	if ref == "" {
		return "", "", errors.New("plugin ref must not be empty")
	}
	// 形如 "db:postgres" / ":echo"
	for i := 0; i < len(ref); i++ {
		if ref[i] == ':' {
			kind, driver = ref[:i], ref[i+1:]
			break
		}
	}
	if driver == "" {
		return "", "", fmt.Errorf("plugin ref %q: missing driver", ref)
	}
	if kind == "" {
		// kind 由 driver 推断（echo→echo；其余须显式）
		return "", driver, nil
	}
	switch kind {
	case "db", "mq", "file", "echo":
	default:
		return "", "", fmt.Errorf("plugin ref %q: unknown kind %q (want db|mq|file)", ref, kind)
	}
	return kind, driver, nil
}
