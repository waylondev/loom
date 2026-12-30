package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"
)

// InstanceSpec 是一条要写进 config 的实例声明（ADR-141）。
//
// 只有"声明面"的字段：id / plugin / config / credentials / root。能力声明
// （capabilities / capabilities_file）刻意不在这里——它们通常是 spec 的生成物，
// 由生成器自己写独立文件，不该被"登录一个实例"顺手写进来（ADR-125 的分工）。
type InstanceSpec struct {
	ID          string
	Plugin      string
	Config      map[string]any
	Credentials map[string]string
	Root        string
	// CapabilitiesFile 是**生成物**的引用（ADR-125）：spec 派生出来的能力声明
	// 放独立文件，config 里只留这一行，用户手写的 config 就不会被生成器重写。
	CapabilitiesFile string
}

// UpsertInstance 把一条实例写进 config 文件，返回 (created, replaced, err)。
//
// 为什么不是 `File → yaml.Marshal → 覆盖`：config 是**用户手写**的东西，里面有
// 注释、顺序、空行。整份重写会把注释丢光，用户下次打开文件已经认不出是自己写的。
// 所以走 yaml.Node：只替换/追加 `instances` 下面的那一个节点，其余原样保留。
//
// 两种形态都要接（02 §4 映射态、早期数组态）：数组态遇到写入会被**就地转成映射态**
// ——写入本身已经在改文件，与其保留一个"只读兼容但写不进去"的形态，不如一次性归一，
// 免得下次读的人以为两种形态各有语义。
//
// 原子性：先写临时文件 → 用 config.Load 校验临时文件**能被读回来** → rename 覆盖。
// 校验放在 rename 之前，是为了让"写坏了配置"这件事在磁盘上永远不成立：宁可这次
// login 失败，也不要把用户原来能用的 config 换成一个起不来的。
func UpsertInstance(path string, spec InstanceSpec) (created, replaced bool, err error) {
	if spec.ID == "" {
		return false, false, errors.New("instance id is empty")
	}
	if spec.Plugin == "" {
		return false, false, fmt.Errorf("instance %q: plugin is empty", spec.ID)
	}

	var perm os.FileMode = 0o600
	raw, rerr := os.ReadFile(path)
	switch {
	case rerr == nil:
		if st, serr := os.Stat(path); serr == nil {
			perm = st.Mode().Perm()
		}
	case errors.Is(rerr, os.ErrNotExist):
		raw = []byte("# loom 配置（由 loom login 创建；instances 是映射，键即实例名）\nversion: 1\ninstances: {}\n")
		created = true
	default:
		return false, false, fmt.Errorf("read config %s: %w", path, rerr)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	rootMap, err := documentMapping(&doc)
	if err != nil {
		return false, false, fmt.Errorf("config %s: %w", path, err)
	}
	instancesNode, err := ensureInstancesMapping(rootMap)
	if err != nil {
		return false, false, fmt.Errorf("config %s: %w", path, err)
	}

	value := instanceNode(spec)
	replaced = false
	for i := 0; i+1 < len(instancesNode.Content); i += 2 {
		if instancesNode.Content[i].Value != spec.ID {
			continue
		}
		instancesNode.Content[i+1] = value
		replaced = true
		break
	}
	if !replaced {
		// 追加会让一个空映射 `{}`（流式）长出流式条目：`instances: {a: {...}}` 一条一行，
		// diff 起来没法看。第一次真正加实例时把这一层切成块式（原有内容与注释不动）。
		instancesNode.Style = 0
		instancesNode.Content = append(instancesNode.Content,
			scalar(spec.ID), value)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return false, false, fmt.Errorf("render config %s: %w", path, err)
	}
	_ = enc.Close()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, false, fmt.Errorf("create config dir %s: %w", dir, err)
	}
	tmp, terr := os.CreateTemp(dir, ".loom-config-*")
	if terr != nil {
		return false, false, fmt.Errorf("config %s: temp: %w", path, terr)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return false, false, fmt.Errorf("config %s: chmod: %w", path, err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return false, false, fmt.Errorf("config %s: write: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return false, false, fmt.Errorf("config %s: close: %w", path, err)
	}
	// 落地前自检：渲染出来的这份必须能被 Load 读回来（含未知键校验、能力文件校验）。
	if _, lerr := Load(tmpName); lerr != nil {
		return false, false, fmt.Errorf("写入后的配置无法通过校验，已放弃（原文件未改动）: %w", lerr)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return false, false, fmt.Errorf("config %s: rename: %w", path, err)
	}
	return created, replaced, nil
}

// documentMapping 拿到顶层映射节点（空文件 → 新建 version: 1）。
func documentMapping(doc *yaml.Node) (*yaml.Node, error) {
	if doc.Kind == yaml.DocumentNode {
		if len(doc.Content) == 0 {
			doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
		}
		doc = doc.Content[0]
	}
	if doc.Kind == 0 {
		doc.Kind = yaml.MappingNode
		doc.Tag = "!!map"
	}
	if doc.Kind != yaml.MappingNode {
		return nil, errors.New("顶层必须是映射（version/instances）")
	}
	// 顶层若是空的（只写了注释），补一个 version 进去，保持文件自解释。
	if !hasKey(doc, "version") {
		doc.Content = append([]*yaml.Node{scalar("version"), scalarRaw("1")}, doc.Content...)
	}
	return doc, nil
}

// ensureInstancesMapping 定位 instances 节点，必要时创建；数组态就地归一成映射态。
func ensureInstancesMapping(rootMap *yaml.Node) (*yaml.Node, error) {
	for i := 0; i+1 < len(rootMap.Content); i += 2 {
		if rootMap.Content[i].Value != "instances" {
			continue
		}
		node := rootMap.Content[i+1]
		switch node.Kind {
		case yaml.MappingNode:
			return node, nil
		case yaml.SequenceNode:
			m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			for _, item := range node.Content {
				if item.Kind != yaml.MappingNode {
					return nil, errors.New("instances 数组里存在非映射元素，无法归一（请手工整理）")
				}
				id := ""
				rest := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				for j := 0; j+1 < len(item.Content); j += 2 {
					if item.Content[j].Value == "id" {
						id = item.Content[j+1].Value
						continue
					}
					rest.Content = append(rest.Content, item.Content[j], item.Content[j+1])
				}
				if id == "" {
					return nil, errors.New("instances 数组里有元素缺 id，无法归一（请手工整理）")
				}
				m.Content = append(m.Content, scalar(id), rest)
			}
			*node = *m
			return node, nil
		case 0:
			// `instances:` 后面什么都没写 → 空映射。
			*node = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			return node, nil
		}
		return nil, errors.New("instances 必须是映射或数组")
	}
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	rootMap.Content = append(rootMap.Content, scalar("instances"), node)
	return node, nil
}

// instanceNode 生成一条实例的映射节点（键序固定，便于 diff）。
func instanceNode(spec InstanceSpec) *yaml.Node {
	m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	m.Content = append(m.Content, scalar("plugin"), scalar(spec.Plugin))
	if spec.Root != "" {
		m.Content = append(m.Content, scalar("root"), scalar(spec.Root))
	}
	if len(spec.Config) > 0 {
		cfg := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range sortedKeys(spec.Config) {
			v := &yaml.Node{}
			if err := v.Encode(spec.Config[k]); err != nil {
				// 编码失败只可能来自不可表达的类型（函数/通道）：退化成字符串，
				// 由随后的 Load 校验拦下，而不是把 nil 写进文件。
				v = scalar(fmt.Sprint(spec.Config[k]))
			}
			cfg.Content = append(cfg.Content, scalar(k), v)
		}
		m.Content = append(m.Content, scalar("config"), cfg)
	}
	if spec.CapabilitiesFile != "" {
		m.Content = append(m.Content, scalar("capabilities_file"), scalar(spec.CapabilitiesFile))
	}
	if len(spec.Credentials) > 0 {
		cred := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range sortedKeys(spec.Credentials) {
			cred.Content = append(cred.Content, scalar(k), scalar(spec.Credentials[k]))
		}
		m.Content = append(m.Content, scalar("credentials"), cred)
	}
	return m
}

func scalar(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }

func scalarRaw(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }

func hasKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
