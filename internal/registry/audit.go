package registry

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Issue 是一条**声明自洽**诊断（ADR-052，`loom plugin check` 的唯一事实源）。
//
// 它与 Validate 的分工：
//
//   - Validate 是**闸门**：宿主加载 manifest 时执行，不通过就不装、不起。
//   - Audit 是**体检报告**：只陈述"声明之间是否互相兑现"，宿主不据此拦截任何调用。
//     插件作者与 CI 用它提前发现"声明写了但永远不会生效"这类空转（--strict 才会变成非零退出）。
//
// 状态取值固定为 pass / warn / fail，agent 不需要读 detail 也能分支。
type Issue struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Issue 状态常量（错误码风格：单一定义点，禁止散落字面量）。
const (
	IssuePass = "pass"
	IssueWarn = "warn"
	IssueFail = "fail"
)

// Audit 逐项陈述 manifest 的声明是否互相兑现（不涉及策略、不涉及目标系统权限）。
//
// 覆盖四项：
//  1. capabilities：格式与 kind 归属已由 Validate 保证，这里只做汇总陈述；
//  2. input-schema：每个能力是否自带 config_schemas（缺省合法但 agent 只能盲调 → warn）；
//  3. output-schema：每个能力是否自带 output_schemas（同上）；
//  4. boundary-param：每条边界的 param 是否真的在适用能力的入参里声明——
//     否则这条边界永远不会被触发（声明存在但无效果）。
//  5. write-audit：写能力是否全部落在 capabilities 内（Validate 已保，陈述审计覆盖面）。
func (m *Manifest) Audit() []Issue {
	out := []Issue{{
		Check:  "capabilities",
		Status: IssuePass,
		Detail: fmt.Sprintf("%d 个能力满足 <kind>.<name>（ADR-013）", len(m.Capabilities)),
	}}

	out = append(out, schemaCoverage("input-schema", "config_schemas", m.Capabilities, m.ConfigSchemas))
	out = append(out, schemaCoverage("output-schema", "output_schemas", m.Capabilities, m.OutputSchemas))
	out = append(out, m.auditBoundaries())

	out = append(out, Issue{
		Check:  "write-audit",
		Status: IssuePass,
		Detail: fmt.Sprintf("%d 个写能力已进入审计分类（ADR-043）", len(m.WriteCapabilities)),
	})
	return out
}

// schemaCoverage 检查每个能力是否都声明了入参/出参 schema。
//
// 缺省是**合法**的（03 §4.2：旧插件不声明 → schema 省略 properties），
// 所以这里只能是 warn：能力能调，但 agent 无法自省参数形状。
func schemaCoverage(check, field string, caps []string, schemas map[string]json.RawMessage) Issue {
	var missing []string
	for _, c := range caps {
		if _, ok := schemas[c]; !ok {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return Issue{Check: check, Status: IssuePass,
			Detail: fmt.Sprintf("每个能力都声明了 %s", field)}
	}
	return Issue{Check: check, Status: IssueWarn,
		Detail: fmt.Sprintf("能力未声明 %s（agent 只能盲调）: %s", field, strings.Join(missing, ", "))}
}

// auditBoundaries 校验边界参数与入参声明是否对齐。
//
// 一条边界的语义是"调用时把这个参数当作 root 内的相对路径来判定"，
// 如果该能力压根不声明这个入参（或压根没有入参 schema），这条边界就永远不会触发：
// 声明还在，效果为零。这不是权限问题，是**声明没兑现**，所以算 fail。
func (m *Manifest) auditBoundaries() Issue {
	if len(m.Boundaries) == 0 {
		return Issue{Check: "boundary-param", Status: IssuePass, Detail: "未声明边界"}
	}
	var bad []string
	for _, b := range m.Boundaries {
		caps := m.Capabilities
		if b.Capability != "" {
			caps = []string{b.Capability}
		}
		for _, c := range caps {
			props, ok := schemaProperties(m.ConfigSchemas[c])
			if !ok {
				bad = append(bad, c+" 未声明入参，边界 "+b.Param+" 永不生效")
				continue
			}
			if _, has := props[b.Param]; !has {
				bad = append(bad, c+" 的入参里没有 "+b.Param)
			}
		}
	}
	if len(bad) > 0 {
		return Issue{Check: "boundary-param", Status: IssueFail,
			Detail: "边界参数未在入参中声明: " + strings.Join(bad, "; ")}
	}
	return Issue{Check: "boundary-param", Status: IssuePass,
		Detail: fmt.Sprintf("%d 条边界的参数都在对应能力入参中声明", len(m.Boundaries))}
}

// schemaProperties 取一份入参 schema 的 properties；无法解析或没有 properties 时 ok=false。
func schemaProperties(raw json.RawMessage) (map[string]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var sch struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		return nil, false
	}
	if sch.Properties == nil {
		return nil, false
	}
	return sch.Properties, true
}
