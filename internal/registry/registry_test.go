package registry

import (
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

// TestBinaryName 二进制命名回归（06 §3：Windows 加 .exe）。
func TestBinaryName(t *testing.T) {
	if n := BinaryName("db", "postgres"); n == "" {
		t.Error("BinaryName must not be empty")
	}
}