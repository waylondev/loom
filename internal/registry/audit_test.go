package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

// okManifest 构造一份"处处兑现"的 manifest（形如 file-sftp：全能力都声明 path）。
func okManifest() *Manifest {
	pathSchema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
	plusSchema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"data":{"type":"string"}}}`)
	return &Manifest{
		Kind:         "file",
		Driver:       "sftp",
		Version:      "0.1.0",
		SDKVersion:   "0.1.0",
		Capabilities: []string{"file.open", "file.write"},
		ConfigSchemas: map[string]json.RawMessage{
			"file.open":  pathSchema,
			"file.write": plusSchema,
		},
		OutputSchemas: map[string]json.RawMessage{
			"file.open":  json.RawMessage(`{"type":"object"}`),
			"file.write": json.RawMessage(`{"type":"object"}`),
		},
		WriteCapabilities: []string{"file.write"},
		Boundaries:        []Boundary{{Param: "path", Source: "root"}},
	}
}

// findIssue 取指定 check 的唯一诊断（缺项直接失败，防"静默少一项"）。
func findIssue(t *testing.T, issues []Issue, check string) Issue {
	t.Helper()
	var found []Issue
	for _, it := range issues {
		if it.Check == check {
			found = append(found, it)
		}
	}
	if len(found) != 1 {
		t.Fatalf("check %q 出现 %d 次，want 1", check, len(found))
	}
	return found[0]
}

// TestAuditAllPass 全兑现的 manifest：五项都 pass，无 warn。
func TestAuditAllPass(t *testing.T) {
	issues := okManifest().Audit()
	if len(issues) != 5 {
		t.Fatalf("诊断项数 = %d，want 5", len(issues))
	}
	for _, it := range issues {
		if it.Status != IssuePass {
			t.Errorf("%s = %s (%s)，want pass", it.Check, it.Status, it.Detail)
		}
	}
}

// TestAuditBoundaryParamNotDeclared：能力级边界指向未声明的入参 → fail（边界永不生效）。
func TestAuditBoundaryParamNotDeclared(t *testing.T) {
	m := okManifest()
	m.Boundaries = []Boundary{{Capability: "file.open", Param: "key", Source: "root"}}
	it := findIssue(t, m.Audit(), "boundary-param")
	if it.Status != IssueFail {
		t.Fatalf("status = %s，want fail", it.Status)
	}
	if !strings.Contains(it.Detail, "key") || !strings.Contains(it.Detail, "file.open") {
		t.Errorf("detail 未指出能力与参数: %s", it.Detail)
	}
}

// TestAuditBoundaryOnCapabilityWithoutSchema：能力压根没声明入参 → fail。
func TestAuditBoundaryOnCapabilityWithoutSchema(t *testing.T) {
	m := okManifest()
	delete(m.ConfigSchemas, "file.write")
	it := findIssue(t, m.Audit(), "boundary-param")
	if it.Status != IssueFail || !strings.Contains(it.Detail, "file.write") {
		t.Fatalf("status=%s detail=%s，want fail 且含 file.write", it.Status, it.Detail)
	}
}

// TestAuditSchemaCoverageWarns：缺 schema 合法但告警（agent 只能盲调）。
func TestAuditSchemaCoverageWarns(t *testing.T) {
	m := okManifest()
	delete(m.ConfigSchemas, "file.open")
	delete(m.OutputSchemas, "file.write")
	issues := m.Audit()
	in := findIssue(t, issues, "input-schema")
	if in.Status != IssueWarn || !strings.Contains(in.Detail, "file.open") {
		t.Fatalf("input-schema = %s (%s)，want warn 且含 file.open", in.Status, in.Detail)
	}
	out := findIssue(t, issues, "output-schema")
	if out.Status != IssueWarn || !strings.Contains(out.Detail, "file.write") {
		t.Fatalf("output-schema = %s (%s)，want warn 且含 file.write", out.Status, out.Detail)
	}
}

// TestAuditNoBoundaries：不声明边界 → pass（边界是可选的）。
func TestAuditNoBoundaries(t *testing.T) {
	m := okManifest()
	m.Boundaries = nil
	it := findIssue(t, m.Audit(), "boundary-param")
	if it.Status != IssuePass {
		t.Fatalf("status = %s，want pass", it.Status)
	}
}
