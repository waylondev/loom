package main

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/loom-cli/loom-sdk/types"
)

// TestBuildConnConfigSimpleProtocol 断言连接使用 simple protocol：
// 只有它能让整串 SQL（多语句、PL/pgSQL 块）原样交给 PG，与 psql 一致。
// 同时断言**没有**任何只读开关——权限归 PG 账号。
func TestBuildConnConfigSimpleProtocol(t *testing.T) {
	pc, err := buildConnConfig(types.ConnConfig{
		DSN: "postgres://u:p@127.0.0.1:5432/db?sslmode=disable",
	})
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if pc.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Fatalf("exec mode=%v (want simple protocol)", pc.DefaultQueryExecMode)
	}
	if got := pc.RuntimeParams["default_transaction_read_only"]; got != "" {
		t.Fatalf("plugin must not inject read-only param, got %q", got)
	}
	// DSN 的其它参数不被破坏
	if pc.User != "u" || pc.Database != "db" {
		t.Errorf("dsn parse broken: user=%q db=%q", pc.User, pc.Database)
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

// TestNormNumeric 断言 NUMERIC 归一化为十进制文本，而非泄漏 pgtype.Numeric
// 的内部 big.Int/Exp 结构（回归：曾输出 "{13500000 -2 false finite true}"）。
func TestNormNumeric(t *testing.T) {
	// 120000.50 = 12000050 * 10^-2
	n := pgtype.Numeric{Int: big.NewInt(12000050), Exp: -2, Valid: true}
	got := norm(n)
	if got != "120000.50" {
		t.Fatalf("Numeric → 十进制文本，got %v", got)
	}
}
