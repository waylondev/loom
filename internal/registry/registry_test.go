package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestManifestValidateDialect ADR-013：manifest guard.dialect 枚举校验。
//
//	db 能力（capabilities 含 db.query/db.write）：
//	  - guard.sql_param 缺 → fail-closed（H2，05 §1.1）
//	  - guard.dialect 非法值 → 拒绝（typo 不得静默回退 generic）
//	  - guard.dialect 合法（含缺省=generic）→ 通过
//	非 db 能力（mq/file）不受 dialect 声明约束。
func TestManifestValidateDialect(t *testing.T) {
	base := func(caps []string, sqlParam, dialect string) *Manifest {
		return &Manifest{
			Kind: "db", Driver: "x", Version: "0.1.0", SDKVersion: "0.1.0",
			Capabilities: caps,
			Guard:        Guard{SQLParam: sqlParam, Dialect: dialect},
		}
	}
	mq := func() *Manifest {
		return &Manifest{Kind: "mq", Driver: "k", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"mq.consume", "mq.publish"}}
	}
	file := func() *Manifest {
		return &Manifest{Kind: "file", Driver: "s", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"file.list", "file.open", "file.write", "file.delete"}}
	}

	// H2：db 能力必须声明 sql_param
	if err := base([]string{"db.query"}, "", "").Validate(); err == nil {
		t.Error("db capability without sql_param must fail (H2 fail-closed)")
	}

	// ADR-013：合法枚举通过
	for _, d := range []string{"", "generic", "postgres", "mysql", "oracle", "redis"} {
		if err := base([]string{"db.query", "db.write"}, "sql", d).Validate(); err != nil {
			t.Errorf("valid dialect %q must pass: %v", d, err)
		}
	}

	// ADR-013：非法值拒绝（fail-closed，防 typo 静默回退 generic）
	for _, d := range []string{"pg", "Postgres", "REDIS", "mongodb", "sqlite", "nosql", "snowflake"} {
		err := base([]string{"db.query"}, "sql", d).Validate()
		if err == nil {
			t.Errorf("invalid dialect %q must fail", d)
			continue
		}
		if !strings.Contains(err.Error(), "guard.dialect") {
			t.Errorf("invalid dialect %q error should mention guard.dialect: %v", d, err)
		}
	}

	// ADR-013：db.schema（无 SQL 入参能力）声明非法 dialect 也拒绝（dialect 是 db 类声明，枚举校验与该能力是否承载 SQL 无关）
	if err := base([]string{"db.schema"}, "", "bogus").Validate(); err == nil {
		t.Error("invalid dialect on db.schema-only manifest must fail")
	}

	// 非 db 能力不受 dialect 约束（mq/file 无需声明；即便声明也不参与 db 校验）
	if err := mq().Validate(); err != nil {
		t.Errorf("mq manifest must pass: %v", err)
	}
	if err := file().Validate(); err != nil {
		t.Errorf("file manifest must pass: %v", err)
	}
}

// TestManifestValidateConfigSchemas ADR-016：config_schemas 校验。
//
//   - 声明的能力名必须在 capabilities 里（防幽灵 schema）；
//   - 值必须是合法 JSON 对象（draft-07 本体宿主不执行校验，合成时透传）；
//   - 不声明（旧插件）→ 通过（向后兼容）。
func TestManifestValidateConfigSchemas(t *testing.T) {
	ok := func(caps []string, schemas map[string]json.RawMessage) *Manifest {
		return &Manifest{Kind: "db", Driver: "x", Version: "0.1.0", SDKVersion: "0.1.0",
			Capabilities: caps, ConfigSchemas: schemas, Guard: Guard{SQLParam: "sql"}}
	}
	validSchema := json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}}}`)

	// 合法：声明能力的 schema 通过
	m := ok([]string{"db.query", "db.write"}, map[string]json.RawMessage{
		"db.query": validSchema,
		"db.write": validSchema,
	})
	if err := m.Validate(); err != nil {
		t.Errorf("valid config_schemas must pass: %v", err)
	}

	// 幽灵 schema：能力未在 capabilities 声明 → 拒绝
	m = ok([]string{"db.query"}, map[string]json.RawMessage{"db.write": validSchema})
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "config_schemas") {
		t.Errorf("ghost config_schema must fail mentioning config_schemas: %v", err)
	}

	// 非法 JSON → 拒绝
	m = ok([]string{"db.query"}, map[string]json.RawMessage{"db.query": json.RawMessage(`{not json`)})
	if err := m.Validate(); err == nil {
		t.Error("invalid JSON schema must fail")
	}

	// 空值 → 拒绝
	m = ok([]string{"db.query"}, map[string]json.RawMessage{"db.query": json.RawMessage(``)})
	if err := m.Validate(); err == nil {
		t.Error("empty schema must fail")
	}

	// 旧插件不声明 → 通过（向后兼容）
	if err := ok([]string{"db.query"}, nil).Validate(); err != nil {
		t.Errorf("legacy manifest without config_schemas must pass: %v", err)
	}
}

// TestBinaryName 二进制命名回归（06 §3：Windows 加 .exe）。
func TestBinaryName(t *testing.T) {
	if n := BinaryName("db", "postgres"); n == "" {
		t.Error("BinaryName must not be empty")
	}
}

// TestManifestValidateCapability ADR-013 ①：能力名**机制化**校验。
//
//	不再按"已知能力名枚举"拒绝新能力；只校验：
//	  - 格式：<kind>.<name>（两段非空、仅 [a-z0-9._-]、'.' 恰好一个）；
//	  - 归属：前缀等于 manifest 声明的 Kind（防跨 kind 伪装）。
func TestManifestValidateCapability(t *testing.T) {
	ok := func(caps []string) *Manifest {
		t.Helper()
		return &Manifest{Kind: "db", Driver: "x", Version: "0.1.0", SDKVersion: "0.1.0",
			Capabilities: caps, Guard: Guard{SQLParam: "sql"}}
	}

	// 既有能力全兼容（回归）
	for _, m := range []*Manifest{
		{Kind: "db", Driver: "f", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"db.query", "db.write", "db.schema"}, Guard: Guard{SQLParam: "sql"}},
		{Kind: "mq", Driver: "k", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"mq.consume", "mq.publish"}},
		{Kind: "file", Driver: "s", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"file.list", "file.open", "file.write", "file.delete"}},
		{Kind: "echo", Driver: "e", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"echo.echo"}},
	} {
		if err := m.Validate(); err != nil {
			t.Errorf("known manifest must pass: %v", err)
		}
	}

	// 新 kind/新能力不再被枚举拒绝（格式+归属合法即通过）——ADR-013 机制化校验核心
	for _, m := range []*Manifest{
		{Kind: "nosql", Driver: "m", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"nosql.query", "nosql.write"}},
		{Kind: "cache", Driver: "r", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"cache.get", "cache.set"}},
		{Kind: "db", Driver: "o", Version: "1", SDKVersion: "0.1.0",
			Capabilities: []string{"db.custom_query", "db.schema"}, Guard: Guard{SQLParam: "sql"}},
	} {
		if err := m.Validate(); err != nil {
			t.Errorf("new kind/capability must pass (mechanistic): %v", err)
		}
	}

	// 格式违规 → 拒绝
	badFormats := [][]string{
		{"dbquery"},   // 无 '.'
		{".query"},    // 空前缀
		{"db."},       // 空后缀
		{"db.run!"},   // 非法字符
		{"db.q.uery"}, // 多个 '.'
		{"db..query"}, // 空段
	}
	for _, caps := range badFormats {
		if err := ok(caps).Validate(); err == nil {
			t.Errorf("bad format %v must fail", caps)
		}
	}

	// 前缀归属违规（跨 kind 伪装）→ 拒绝
	if err := ok([]string{"mq.consume"}).Validate(); err == nil {
		t.Error("capability prefix not equal kind must fail (cross-kind spoof)")
	}
	if err := ok([]string{"db.query", "file.write"}).Validate(); err == nil {
		t.Error("mixed-kind capability must fail")
	}

	// Kind 本身非法字符 → 拒绝（专门报 kind）
	badKind := Manifest{Kind: "db:1", Driver: "x", Version: "1", SDKVersion: "0.1.0",
		Capabilities: []string{"db.query"}, Guard: Guard{SQLParam: "sql"}}
	if err := badKind.Validate(); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Errorf("invalid kind must fail mentioning kind: %v", err)
	}
}
