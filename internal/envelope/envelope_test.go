package envelope

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestEnvelopeVersion ADR-050：envelope_version 恒在、恒为当前代号，
// 且位于首键（尾部工具 `head -c` 一眼可见代数，不必解析整行）。
func TestEnvelopeVersion(t *testing.T) {
	env := OK("version", "", "", map[string]any{"version": "0.4.0"}, 0)

	var b bytes.Buffer
	if err := Write(&b, env); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !bytes.HasPrefix(b.Bytes(), []byte(`{"envelope_version":1,`)) {
		t.Fatalf("envelope_version 必须是首键且为 1，实际：%s", b.String())
	}
	var m map[string]any
	if err := json.Unmarshal(b.Bytes(), &m); err != nil {
		t.Fatalf("信封不是合法 JSON: %v", err)
	}
	if m["envelope_version"] != float64(EnvelopeSchemaVersion) {
		t.Errorf("envelope_version=%v (want %d)", m["envelope_version"], EnvelopeSchemaVersion)
	}
}

// TestEnvelopeVersionOnFail 失败路径同样携带（字段集恒定，不因 ok=false 变化）。
func TestEnvelopeVersionOnFail(t *testing.T) {
	env := FailFor("db.query", "CONNECT_FAILED", "connection refused", 5)

	var b bytes.Buffer
	if err := Write(&b, env); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !bytes.HasPrefix(b.Bytes(), []byte(`{"envelope_version":1,`)) {
		t.Fatalf("失败信封缺 envelope_version：%s", b.String())
	}
}

// TestWriteFallbackKeepsVersion marshaling 失败的兜底字符串也必须是同一代信封——
// 否则"宿主 bug"会伪装成"旧版信封"，正是 ADR-050 要消除的歧义。
func TestWriteFallbackKeepsVersion(t *testing.T) {
	env := OK("db.query", "prod", "db-postgres", make(chan int), 0) // chan 不可 marshal

	var b bytes.Buffer
	if err := Write(&b, env); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b.Bytes(), &m); err != nil {
		t.Fatalf("兜底信封不是合法 JSON: %v\n%s", err, b.String())
	}
	if m["envelope_version"] != float64(EnvelopeSchemaVersion) {
		t.Errorf("兜底信封 envelope_version=%v (want %d)", m["envelope_version"], EnvelopeSchemaVersion)
	}
	if m["ok"] != false {
		t.Errorf("兜底信封 ok=%v (want false)", m["ok"])
	}
}
