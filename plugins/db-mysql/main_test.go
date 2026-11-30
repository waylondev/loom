package main

import (
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestNormalizeDSNMultiStatements 断言 DSN 强制多语句放行（完整客户端语义），
// 且用户已带该参数时不重复追加。
func TestNormalizeDSNMultiStatements(t *testing.T) {
	got := normalizeDSN("user:p@tcp(127.0.0.1:3306)/db")
	if !strings.Contains(got, "multiStatements=true") {
		t.Fatalf("dsn must enable multiStatements, got %q", got)
	}
	// 已带参数 → 不重复
	got2 := normalizeDSN("user:p@tcp(h)/db?multiStatements=true&parseTime=true")
	if strings.Count(got2, "multiStatements") != 1 {
		t.Fatalf("must not duplicate multiStatements, got %q", got2)
	}
}

// TestManifestContract manifest 自述必须满足宿主 registry.Validate 的 fail-closed 要求。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "db" || m.Driver != "mysql" {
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

// TestQueryErrClassify 错误分类：连接类 → CONNECT_FAILED，其余 → GENERIC（原文保真）。
func TestQueryErrClassify(t *testing.T) {
	pe, ok := queryErr(&fakeErr{"dial tcp 127.0.0.1:3306: connect: connection refused"}).(*types.PluginError)
	if !ok || pe.Code != types.ErrConnectFailed {
		t.Errorf("connection error must be CONNECT_FAILED, got %v", pe)
	}
	pe2, ok := queryErr(&fakeErr{"Error 1146: Table 'db.x' doesn't exist"}).(*types.PluginError)
	if !ok || pe2.Code != types.ErrGeneric {
		t.Errorf("statement error must be GENERIC, got %v", pe2)
	}
	if !strings.Contains(pe2.Message, "1146") {
		t.Errorf("message must preserve original text, got %q", pe2.Message)
	}
}

// TestNormJSONSafe 结果值必须可 JSON 序列化（信封约束）。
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

type fakeErr struct{ msg string }

func (e *fakeErr) Error() string { return e.msg }
