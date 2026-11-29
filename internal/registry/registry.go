// Package registry 定义插件清单（manifest）与发现规则（04 §3 + 06 §3 权威）。
// 插件名：loom-plugin-<kind>-<driver>[.exe]；宿主从 --plugin-dir（默认 ~/.loom/plugins）
// 或 PATH 发现。
package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	loomrt "github.com/loom-cli/loom/internal/runtime"
)

// Manifest 是插件自述（04 §3 权威）。
// host 通过 `loom-plugin-<kind>-<driver> validate` 子命令取得（插件启动时输出 JSON）。
type Manifest struct {
	Kind    string `json:"kind"`
	Driver  string `json:"driver"`
	Version string `json:"version"`

	// SDKVersion 是插件构建所用的 loom-sdk 版本（04 §3.3 握手校验）。
	SDKVersion string `json:"sdk_version"`

	// Capabilities 声明能力（如 db.query / db.write / mq.consume…）。
	Capabilities []string `json:"capabilities"`

	// ConfigSchemas（ADR-016）：capability → 入参 JSON Schema（draft-07）。
	// 宿主 `loom schema <service>` 据此合成 draft-07 properties（03 §4.2）。
	// 向后兼容新增：旧插件不声明（nil）→ schema 省略 properties（仍输出 $schema/output）。
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`

	// OutputSchemas（ADR-041）：capability → 出参 JSON Schema（draft-07）。
	// 元驱动下，出参不再由宿主从 SDK 类型反射推导（旧 outschema.go），而是插件
	// 自述——能力签名（入参+出参）完全归插件，宿主只搬运。`loom schema` 的
	// `output` 字段直接取此 schema（缺省 → 省略 output）。
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"`
}

// Capability 名不再枚举（ADR-041 元驱动）：能力名由插件 manifest 自述，
// 宿主只做机制化格式校验（validCapability：<kind>.<name>）。见 Manifest.Validate。

// BinaryName 返回插件二进制名（06 §3 权威，Windows 加 .exe）。
func BinaryName(kind, driver string) string {
	n := "loom-plugin-" + kind + "-" + driver
	if runtime.GOOS == "windows" {
		n += ".exe"
	}
	return n
}

// Find 在 dir（默认 ~/.loom/plugins）与 PATH 中查找插件二进制。
// 返回绝对路径；找不到 → 错误（PLUGIN_UNAVAILABLE 语义，宿主侧转换）。
func Find(kind, driver, dir string) (string, error) {
	name := BinaryName(kind, driver)
	candidates := []string{}
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	// PATH 兜底（06 §3：PATH 命中需二进制可执行且同名）
	if p, err := exec.LookPath(name); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		st, err := os.Stat(c)
		if err != nil {
			continue
		}
		if st.IsDir() {
			continue
		}
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		return abs, nil
	}
	return "", fmt.Errorf("plugin binary %q not found (dir=%s, PATH searched)", name, dir)
}

// ReadManifest 读插件的 manifest（执行 `validate` 子命令，取其 stdout JSON）。
//
// **插件不可信**：manifest 内容仅作声明，不作执行依据（路径边界在宿主 pathroot）。
// validate 的输出被当作 JSON 解析；解析失败 → 插件不可用。
//
// **环境最小化（T9）**：validate 同样是**插件进程**，不得继承宿主环境
// （否则 `env:VAR` 凭据与宿主 `LOOM_*` 变量会泄给插件）。
func ReadManifest(bin string, extraEnv []string) (*Manifest, error) {
	cmd := exec.Command(bin, "validate")
	cmd.Env = loomrt.MinimalEnv(extraEnv)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("plugin validate failed: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(out, &m); err != nil {
		// 容忍尾部空白
		trimmed := strings.TrimSpace(string(out))
		if err2 := json.Unmarshal([]byte(trimmed), &m); err2 != nil {
			return nil, fmt.Errorf("plugin validate output is not a manifest JSON: %w", err)
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate 检查 manifest 自洽（04 §3 条款；不涉及策略）。
func (m *Manifest) Validate() error {
	if m.Kind == "" || m.Driver == "" {
		return fmt.Errorf("manifest must declare kind and driver")
	}
	if m.Version == "" {
		return fmt.Errorf("manifest must declare version")
	}
	if m.SDKVersion == "" {
		return fmt.Errorf("manifest must declare sdk_version")
	}
	if len(m.Capabilities) == 0 {
		return fmt.Errorf("manifest must declare at least one capability")
	}
	// ADR-013 ①：能力名**机制化**校验（格式 + kind 归属），不再按已知能力名枚举拒绝新能力。
	// 每个 capability 必须是 <kind>.<name>：两段非空、仅 [a-z0-9._-]、'.' 恰好一个；
	// 且前缀必须等于 manifest 声明的 Kind（db 插件不得声明 mq.consume，防跨 kind 伪装）。
	// 新 kind/能力（nosql.query、cache.get…）格式合法 + 前缀归属即通过，
	// 之后走同一条执行路径（08 §2.1 / ADR-020）。
	kindOK := validNameSegment(m.Kind)
	for _, c := range m.Capabilities {
		if !validCapability(m.Kind, c) {
			if !kindOK {
				return fmt.Errorf("manifest kind %q is invalid (need [a-z0-9._-], non-empty)", m.Kind)
			}
			return fmt.Errorf("invalid capability %q (ADR-013: must be %q.<name>, two non-empty [a-z0-9._-] segments, exactly one '.')",
				c, m.Kind)
		}
	}
	// ADR-016：config_schemas 声明的能力必须也在 capabilities 里（防幽灵 schema）；
	// 值必须是合法 JSON 对象（draft-07 schema 本体宿主不执行校验，合成时透传）。
	if len(m.ConfigSchemas) > 0 {
		for capName, raw := range m.ConfigSchemas {
			if !hasCapStr(m.Capabilities, capName) {
				return fmt.Errorf("manifest config_schemas declares %q but capabilities does not (ADR-016)", capName)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				return fmt.Errorf("manifest config_schemas[%q] must be a JSON object (ADR-016)", capName)
			}
			var probe map[string]any
			if err := json.Unmarshal(raw, &probe); err != nil {
				return fmt.Errorf("manifest config_schemas[%q] is not valid JSON: %v (ADR-016)", capName, err)
			}
		}
	}
	// ADR-041：output_schemas 与 config_schemas 同规校验——声明的能力必须也在
	// capabilities 里，值必须是合法 JSON 对象（draft-07 schema 本体不执行校验）。
	if len(m.OutputSchemas) > 0 {
		for capName, raw := range m.OutputSchemas {
			if !hasCapStr(m.Capabilities, capName) {
				return fmt.Errorf("manifest output_schemas declares %q but capabilities does not (ADR-041)", capName)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				return fmt.Errorf("manifest output_schemas[%q] must be a JSON object (ADR-041)", capName)
			}
			var probe map[string]any
			if err := json.Unmarshal(raw, &probe); err != nil {
				return fmt.Errorf("manifest output_schemas[%q] is not valid JSON: %v (ADR-041)", capName, err)
			}
		}
	}
	return nil
}

// hasCapStr 成员判断（capabilities 短切片线性扫描足够）。
func hasCapStr(caps []string, name string) bool {
	for _, c := range caps {
		if c == name {
			return true
		}
	}
	return false
}

// validNameSegment 校验 kind 段合法：非空且仅 [a-z0-9._-]。
func validNameSegment(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// ValidDriver 校验 driver 名合法：非空且仅 [a-z0-9._-]（供 plugin init 校验）。
func ValidDriver(d string) bool { return validNameSegment(d) }

// validCapability 校验 capability 格式（ADR-013 ①）：<kind>.<name> 且前缀等于 kind。
func validCapability(kind, c string) bool {
	if !validNameSegment(c) {
		return false
	}
	// '.' 恰好一个：前缀 = kind，后缀非空
	i := -1
	for j, r := range c {
		if r == '.' {
			if i != -1 {
				return false // 多个 '.'
			}
			i = j
		}
	}
	if i <= 0 || i == len(c)-1 {
		return false // 无 '.' / 空前缀或空后缀
	}
	return c[:i] == kind
}
