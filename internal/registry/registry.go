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
	"sort"
	"strings"

	loomrt "github.com/waylondev/loom/internal/runtime"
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

	// WriteCapabilities（ADR-043）：显式声明哪些能力走写路径（写审计触发点②）。
	// 取代宿主的"能力名后缀启发式"（.write/.delete/.set/.publish…）——命名是插件
	// 自由，语义归插件。宿主据此记 write_invoke/write_result；这是**审计可观测性
	// 分类**，不是授权层（能否写由目标系统决定，§1.1）。
	// 旧插件不声明 → 宿主回退后缀启发式（兼容期，见 ADR-043）。
	WriteCapabilities []string `json:"write_capabilities,omitempty"`

	// Boundaries（ADR-043）：声明式边界。宿主只实现**机制**（pathroot 归一化 +
	// 越界判定），边界**参数名与来源**归插件声明——这样任意 kind 都能有路径边界
	// （file 的 path、S3 的 key 前缀、对象存储的 bucket path…），宿主不再出现
	// `if kind == "file"`。
	//
	//	{"capability":"file.open","param":"path","source":"root"}
	//
	// source 的可选值目前只有 "root"（取 instance 的 root，由 config.Validate 归一化），
	// 新增 source 必须先写 ADR（它是声明语义的一部分）。
	Boundaries []Boundary `json:"boundaries,omitempty"`
}

// Boundary 是一条声明式边界（ADR-043）。
//
// Capability 留空表示"该 kind 的全部能力"，便于整个插件统一声明。
type Boundary struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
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
//
// **先查 dir，命中就返回，不再扫 PATH**（09 §8.45）：`exec.LookPath` 会遍历
// PATH 每个目录 × 每个 PATHEXT 组合做 stat，Windows 上单次 20–30ms；而 dir 的
// 候选本来就在优先级第一位（06 §3），LookPath 的结论在命中时必然被丢弃。
// 改成惰性查询后语义不变（dir 未命中仍走 PATH 兜底），只是不再为被丢弃的结果付费。
func Find(kind, driver, dir string) (string, error) {
	name := BinaryName(kind, driver)
	if dir != "" {
		if abs, ok := usableBinary(filepath.Join(dir, name)); ok {
			return abs, nil
		}
	}
	// PATH 兜底（06 §3：PATH 命中需二进制可执行且同名）
	if p, err := exec.LookPath(name); err == nil {
		if abs, ok := usableBinary(p); ok {
			return abs, nil
		}
	}
	return "", fmt.Errorf("plugin binary %q not found (dir=%s, PATH searched)", name, dir)
}

// usableBinary 判定路径是否是可用的插件二进制（存在、非目录），并归一化为绝对路径。
func usableBinary(path string) (string, bool) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	return abs, true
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
	// ADR-043：写标记与边界也是声明式契约，必须自洽——
	// 写能力必须在 capabilities 里（否则审计分类指向不存在的路径）；
	// 边界的 capability 要么留空（全 kind），要么在 capabilities 里；
	// param 非空、source 必须是已知取值（新增 source 需 ADR）。
	for _, w := range m.WriteCapabilities {
		if !hasCapStr(m.Capabilities, w) {
			return fmt.Errorf("manifest write_capabilities declares %q but capabilities does not (ADR-043)", w)
		}
	}
	for _, b := range m.Boundaries {
		if b.Param == "" {
			return fmt.Errorf("manifest boundaries entry must declare param (ADR-043)")
		}
		if b.Capability != "" && !hasCapStr(m.Capabilities, b.Capability) {
			return fmt.Errorf("manifest boundaries[%s] declares %q but capabilities does not (ADR-043)", b.Param, b.Capability)
		}
		if b.Source != "root" {
			return fmt.Errorf("manifest boundaries[%s] source %q is not implemented (ADR-043; known: root)", b.Param, b.Source)
		}
	}
	// ADR-045：一条能力可声明多个边界参数（host 逐条判定），但同一 (capability, param)
	// 不得重复；capability 留空意为"全 kind"，与任意具体能力同参数也算冲突——
	// 否则哪条生效取决于顺序，声明就不再是声明。
	type boundKey struct{ capability, param string }
	seenBound := map[boundKey]bool{}
	allKindParam := map[string]bool{}
	for _, b := range m.Boundaries {
		if b.Capability == "" {
			allKindParam[b.Param] = true
		}
		k := boundKey{b.Capability, b.Param}
		if seenBound[k] {
			return fmt.Errorf("manifest boundaries declares %q/%q twice (ADR-045)", b.Capability, b.Param)
		}
		seenBound[k] = true
	}
	for _, b := range m.Boundaries {
		if b.Capability != "" && allKindParam[b.Param] {
			return fmt.Errorf("manifest boundaries declares param %q both for all capabilities and for %q (ADR-045)", b.Param, b.Capability)
		}
	}
	// ADR-045：config_schemas 里的 enum/default 也是声明，必须自洽——
	// enum 只能用于字符串（或字符串数组）入参、非空、元素为字符串；
	// default 必须是标量，且若同时声明 enum，必须是字符串（会参与集合校验）。
	// 宿主只校验"声明是否自洽"，不校验"取值该不该被允许"（§1.1）。
	for _, capName := range sortedKeys(m.ConfigSchemas) {
		if err := validateParamDeclarations(capName, m.ConfigSchemas[capName]); err != nil {
			return err
		}
	}
	return nil
}

// validateParamDeclarations 校验一个能力的 config_schemas 中 enum/default 的自洽性（ADR-045）。
func validateParamDeclarations(capName string, raw json.RawMessage) error {
	var sch struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		return nil // 非法 JSON 已由 ADR-016 分支报过；这里只做声明语义检查
	}
	for _, name := range sortedKeys(sch.Properties) {
		prop := sch.Properties[name]
		if prop == nil {
			continue
		}
		enumRaw, hasEnum := prop["enum"]
		if hasEnum {
			list, ok := enumRaw.([]any)
			if !ok || len(list) == 0 {
				return fmt.Errorf("manifest config_schemas[%q].properties[%q].enum must be a non-empty array (ADR-045)", capName, name)
			}
			for _, e := range list {
				if _, isStr := e.(string); !isStr {
					return fmt.Errorf("manifest config_schemas[%q].properties[%q].enum items must be strings (ADR-045)", capName, name)
				}
			}
			if err := enumOnStringParam(capName, name, prop); err != nil {
				return err
			}
		}
		if d, hasDefault := prop["default"]; hasDefault {
			switch d.(type) {
			case string, float64, bool, int, int64:
			default:
				return fmt.Errorf("manifest config_schemas[%q].properties[%q].default must be a scalar (ADR-045)", capName, name)
			}
			if hasEnum {
				if _, ok := d.(string); !ok {
					return fmt.Errorf("manifest config_schemas[%q].properties[%q].default must be a string when enum is declared (ADR-045)", capName, name)
				}
			}
		}
	}
	return nil
}

// enumOnStringParam 断言 enum 只挂在字符串入参上（字符串标量或 items.type=string 的数组）。
func enumOnStringParam(capName, param string, prop map[string]any) error {
	switch t, _ := prop["type"].(string); t {
	case "string", "":
		return nil
	case "array":
		items, _ := prop["items"].(map[string]any)
		if it, _ := items["type"].(string); it == "string" || it == "" {
			return nil
		}
		return fmt.Errorf("manifest config_schemas[%q].properties[%q].enum requires items.type=string (ADR-045)", capName, param)
	default:
		return fmt.Errorf("manifest config_schemas[%q].properties[%q].enum requires type string or array<string> (ADR-045)", capName, param)
	}
}

// sortedKeys 稳定遍历 map（错误信息可复现）。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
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
