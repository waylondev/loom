package main

import (
	"context"
	"strings"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// TestBuildConnConfigReadOnly 断言连接级只读双保险（ADR-005 / 05 §1.5）：
// WriteAllowed=false → 连接参数强制 default_transaction_read_only=on。
func TestBuildConnConfigReadOnly(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN:          "postgres://u:p@127.0.0.1:5432/db?sslmode=disable",
		WriteAllowed: false,
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if got := pc.RuntimeParams["default_transaction_read_only"]; got != "on" {
		t.Fatalf("read-only param=%q (want on; 连接级只读是第二道防线)", got)
	}
	// DSN 的其它参数不被破坏
	if pc.User != "u" || pc.Database != "db" {
		t.Errorf("dsn parse broken: user=%q db=%q", pc.User, pc.Database)
	}
}

// TestBuildConnConfigWriteAllowed 放行写时必须**移除**只读参数，否则写永远失败。
func TestBuildConnConfigWriteAllowed(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN:          "postgres://u:p@127.0.0.1:5432/db?sslmode=disable",
		WriteAllowed: true,
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if got := pc.RuntimeParams["default_transaction_read_only"]; got != "" {
		t.Fatalf("write path must drop read-only param, got %q", got)
	}
}

// TestBuildConnConfigParams Params → pgx 运行期参数（ADR-018）。
func TestBuildConnConfigParams(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN: "postgres://u@h/db?sslmode=disable",
		Params: map[string]string{
			"application_name": "loom-agent",
			"connect_timeout":  "7",
		},
		WriteAllowed: false,
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc.RuntimeParams["application_name"] != "loom-agent" {
		t.Errorf("application_name=%q", pc.RuntimeParams["application_name"])
	}
	if pc.ConnectTimeout.Seconds() != 7 {
		t.Errorf("connect_timeout=%v", pc.ConnectTimeout)
	}
}

// TestBuildConnConfigBadDSN DSN 缺失/非法 → BAD_ARGUMENT（exit 2），不是崩溃。
func TestBuildConnConfigBadDSN(t *testing.T) {
	if _, err := buildConnConfig(types.ConnConfig{}); err == nil {
		t.Error("empty dsn must fail")
	}
	_, err := buildConnConfig(types.ConnConfig{DSN: "://bad"})
	if err == nil {
		t.Fatal("invalid dsn must fail")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("code=%v (want BAD_ARGUMENT)", err)
	}
}

// TestWriteRejectsWhenReadOnly 插件侧双保险：WriteAllowed=false 时拒绝写，即使宿主放行。
func TestWriteRejectsWhenReadOnly(t *testing.T) {
	i := &impl{conns: map[string]*conn{"demo": {writeAllowed: false}}}
	_, err := i.Write(context.Background(), types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		SQL:             "DELETE FROM t",
	})
	if err == nil {
		t.Fatal("write must be rejected on read-only connection")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("code=%v (want READONLY_VIOLATION)", err)
	}
}

// TestUnknownInstance 未 Connect 就调用 → UNKNOWN_INSTANCE（ADR-010 路由）。
func TestUnknownInstance(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Query(context.Background(), types.QueryRequest{SQL: "SELECT 1"})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("code=%v (want UNKNOWN_INSTANCE)", err)
	}
}

// TestManifestContract manifest 自述必须满足宿主 registry.Validate 的 fail-closed 要求。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "db" || m.Driver != "postgres" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	if m.Guard.SQLParam != "sql" {
		t.Error("guard.sql_param must be declared (05 §1.1 fail-closed)")
	}
	if m.Guard.Dialect != "postgres" {
		t.Errorf("guard.dialect=%q (want postgres, ADR-013)", m.Guard.Dialect)
	}
	for _, c := range m.Capabilities {
		if !strings.HasPrefix(c, "db.") {
			t.Errorf("capability %q must be prefixed with db.", c)
		}
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("capability %q must declare config_schemas (ADR-016)", c)
		}
	}
}

// TestNormJSONSafe 结果值必须可 JSON 序列化（信封约束）：字节串化、时间 RFC3339。
func TestNormJSONSafe(t *testing.T) {
	if got := norm([]byte("abc")); got != "abc" {
		t.Errorf("[]byte → string, got %v", got)
	}
	if got := norm(nil); got != nil {
		t.Errorf("nil → nil, got %v", got)
	}
	if got := norm(int64(7)); got != int64(7) {
		t.Errorf("int64 passthrough, got %v", got)
	}
}
