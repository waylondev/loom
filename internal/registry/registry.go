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

	"github.com/loom-cli/loom/internal/guard"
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
	// 向后兼容新增：旧插件不声明（nil）→ schema 省略 properties（仍输出 $schema/output/readonly）。
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`

	// Guard 是守卫相关声明（04 §3 / 05 §1.1 权威）。
	Guard Guard `json:"guard"`
}

// Guard 是 manifest 里的守卫声明。
type Guard struct {
	// SQLParam 声明哪个 config 参数持有 SQL 文本（05 §1.1 fail-closed）。
	// 举例：db 类 query/write 能力 MUST 声明；缺失 → 拒绝加载。
	SQLParam string `json:"sql_param"`

	// Dialect 声明 db 能力的文法方言（ADR-013）：generic/postgres/mysql/oracle/redis。
	// 宿主 guard.Check 按它分派分类器（redis = 命令文法）。缺省 generic（fail-closed）。
	Dialect string `json:"dialect,omitempty"`
}

// Capability 名常量（04 §4/§5 权威）。
const (
	CapDBQuery   = "db.query"
	CapDBWrite   = "db.write"
	CapDBSchema  = "db.schema"
	CapMQConsume = "mq.consume"
	CapMQPublish = "mq.publish"
	CapFileList  = "file.list"
	CapFileOpen  = "file.open"
	CapFileWrite = "file.write"
	CapFileDel   = "file.delete"
)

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
// **插件不可信**：manifest 内容仅作声明，不作为守卫依据（守卫在宿主）。
// validate 的输出被当作 JSON 解析；解析失败 → 插件不可用。
//
// **环境最小化（T9）**：validate 同样是**插件进程**，不得继承宿主环境
// （否则 `env:VAR` 凭据与 `LOOM_WRITE_POLICY` 会泄给插件）。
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
	// 新 kind/能力（nosql.query、cache.get…）格式合法 + 前缀归属即通过（宿主装配见 ADR-014）。
	declaresSQL := false
	declaresDB := false
	kindOK := validNameSegment(m.Kind)
	for _, c := range m.Capabilities {
		if !validCapability(m.Kind, c) {
			if !kindOK {
				return fmt.Errorf("manifest kind %q is invalid (need [a-z0-9._-], non-empty)", m.Kind)
			}
			return fmt.Errorf("invalid capability %q (ADR-013: must be %q.<name>, two non-empty [a-z0-9._-] segments, exactly one '.')",
				c, m.Kind)
		}
		switch c {
		case CapDBQuery, CapDBWrite:
			declaresSQL = true
			declaresDB = true
		case CapDBSchema:
			declaresDB = true
		}
	}
	// fail-closed：任何 SQL 承载能力必须声明 guard.sqlParam（05 §1.1）
	if declaresSQL && m.Guard.SQLParam == "" {
		return fmt.Errorf("manifest declares db capability but guard.sql_param is empty (fail-closed, 05 §1.1)")
	}
	// ADR-013：db 能力声明的 guard.dialect 必须是合法枚举（generic/postgres/mysql/oracle/redis）。
	// 校验范围是**插件级**（任一 db 能力即可）：dialect 是插件自述文法，db.schema-only 插件
	// 声明非法值同样拒绝（防 typo 静默回退 generic）。缺省 "" 合法 = generic（向后兼容）。
	if declaresDB && m.Guard.Dialect != "" && !guard.ValidDialect(m.Guard.Dialect) {
		return fmt.Errorf("manifest declares db capability with invalid guard.dialect %q (ADR-013: generic/postgres/mysql/oracle/redis)", m.Guard.Dialect)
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
