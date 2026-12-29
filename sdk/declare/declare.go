// Package declare 是**能力声明**的唯一形状（ADR-130）。
//
// 为什么它必须是一份共享代码而不是每个协议插件各抄一遍：能"由数据长出来"的协议
// （HTTP/OpenAPI、gRPC 反射……）交付给宿主的都是同一件东西——`spec_file` + `spec_sha256` +
// `capabilities` + `instance_config`，宿主只认这四个键。抄一遍的代价不是几行代码，
// 而是**形状会分叉**：一处用 yaml 库编出块状，一处手写内联 JSON，两份文件贴进同一个
// config 就是两种字节，而"同形"这句话从此没人能验证。
//
// 本包只做**机械**的事：形状、稳定字节、路径绝对化、摘要、命名归一。
// 具体协议怎么投影出能力（OpenAPI 的 operation、gRPC 的方法）仍然留在插件里——
// 那是协议知识，塞进 SDK 等于让 SDK 认识所有协议（§1.1 零号原则）。
package declare

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Capability 是一个能力在声明里的形状（与宿主读 `capabilities:` 的结构对齐）。
type Capability struct {
	Input  map[string]any `json:"input,omitempty"`
	Output map[string]any `json:"output,omitempty"`
	// Description 是这条能力的**人话**（OpenAPI 的 summary / gRPC 的 leading comment）。
	// 它进宿主 help 的 Short——spec 派生出的上千个命令在此之前都只有 flag 没有说明，
	// agent 只能靠命令名猜（ADR-136）。协议知识仍留在插件里：SDK 只搬运字符串。
	Description string `json:"description,omitempty"`
	// Deprecated 是"官方已标记废弃"的事实（OpenAPI 的 deprecated / gRPC 的 option）。
	// 不隐藏该能力——隐藏等于替调用方做取舍；只在 help 与自省里写明，让选择成为有信息的选择。
	Deprecated bool `json:"deprecated,omitempty"`
	// Write 是审计分类（ADR-043）。协议自身没有读写动词时必须**显式**写出来，
	// 让"为什么这条算写"成为可 review 的事实，而不是读代码才知道。
	Write bool `json:"write,omitempty"`
}

// Skipped 记下"看见了、但没做成能力"的东西（例：gRPC 的流式方法）。
//
// 它不是日志，是声明的一部分：静默消失的能力在 agent 眼里等价于"这个服务没有它"，
// 而"没有"和"没做"是两件需要用户知道的不同的事。
type Skipped struct {
	Method string `json:"method"`
	Reason string `json:"reason"`
}

// Declaration 是 `spec` 子命令输出的全量声明。
type Declaration struct {
	SpecFile       string                `json:"spec_file"`
	SpecSHA256     string                `json:"spec_sha256"`
	Capabilities   map[string]Capability `json:"capabilities"`
	InstanceConfig map[string]string     `json:"instance_config"`
	Skipped        []Skipped             `json:"skipped,omitempty"`
}

// Names 返回排好序的能力名（稳定字节的前提）。
func (d Declaration) Names() []string {
	names := make([]string, 0, len(d.Capabilities))
	for n := range d.Capabilities {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// JSON 是全量声明的机读形态。
func (d Declaration) JSON() ([]byte, error) { return json.MarshalIndent(d, "", "  ") }

// YAML 只输出 `capabilities:` 段——它可以直接存成 capabilities 文件，也可以内联到实例下。
//
// 手写而不用 yaml 库：这一段的形状固定（能力名 → input/output/write），键序与缩进可控，
// 输出的字节**稳定**，贴进 config 不会有惊喜；`input`/`output` 用内联 JSON 也是合法 YAML
// （YAML 是 JSON 的超集）。稳定性由 TestYAMLDeterministic 钉住。
func (d Declaration) YAML() string {
	var b strings.Builder
	b.WriteString("capabilities:\n")
	for _, n := range d.Names() {
		c := d.Capabilities[n]
		in, _ := json.Marshal(c.Input)
		out, _ := json.Marshal(c.Output)
		fmt.Fprintf(&b, "  %s:\n    input: %s\n    output: %s\n    write: %t\n", n, in, out, c.Write)
		// 只在真有时才多写两行：没有 summary 的 spec 输出字节与 0.7.0 之前**逐字相同**
		// （"同形"这件事还得由字节证明）。description 用 JSON 字符串，YAML 里是合法的双引号标量。
		if c.Description != "" {
			dj, _ := json.Marshal(c.Description)
			fmt.Fprintf(&b, "    description: %s\n", dj)
		}
		if c.Deprecated {
			b.WriteString("    deprecated: true\n")
		}
	}
	return b.String()
}

// SHA256File 是声明里的 `spec_sha256` 的唯一算法（16 进制小写，全 64 位）。
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Abs 把声明里的路径绝对化。
//
// 声明里的 `spec_file` / `instance_config.spec` 会被用户原样抄进 `instance.config.spec`，
// 而那个路径按进程 cwd 解析——相对路径意味着"换个目录敲命令就找不到 spec"（ADR-126 决策 5）。
func Abs(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("路径为空")
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Abs(p)
}

// Name 把 (包, 服务, 方法) 归一成一个能力名片段：全小写，非 `[a-z0-9]` 一律变 `_`。
//
// 归一而不是拒绝大小写：能力名是**数据**（要进配置、进 shell、进日志），大小写混杂的
// 名字在命令行上就是不可用的。撞车（两段归一后同名）由调用方在声明期报错——本函数只负责
// 映射本身是纯函数、可单测（ADR-128）。
func Name(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		var b strings.Builder
		for _, r := range strings.ToLower(p) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
		out = append(out, strings.Trim(b.String(), "_"))
	}
	return strings.Join(out, "_")
}

// Kebab 把 schema 键名转成 flag 名（`page_size` → `page-size`）。
//
// host 侧 flag 名的唯一约定就是这一条（ADR-118/120），所以它必须在共享层有一份。
func Kebab(s string) string { return strings.ReplaceAll(s, "_", "-") }
