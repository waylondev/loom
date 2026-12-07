package main

import (
	"context"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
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

// TestQueryErrClassify 错误分类只用驱动类型（ADR-076），原文保真。
//
// 表驱动：连接层（net.Error / sqldriver.ErrBadConn）→ CONNECT_FAILED；
// 授权号 → AUTHORIZATION_FAILED；认证号 → CONNECT_FAILED；
// 其余（表不存在、语法错）→ GENERIC，且 message 与驱动原文逐字一致。
func TestQueryErrClassify(t *testing.T) {
	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	cases := []struct {
		name string
		err  error
		want types.ErrorCode
	}{
		{"dial", netErr, types.ErrConnectFailed},
		{"badconn", fmt.Errorf("write: %w", sqldriver.ErrBadConn), types.ErrConnectFailed},
		{"authz-1142", &mysql.MySQLError{Number: 1142, Message: "SELECT command denied"}, types.ErrAuthorizationFailed},
		{"authn-1045", &mysql.MySQLError{Number: 1045, Message: "Access denied for user"}, types.ErrConnectFailed},
		{"table-not-exist", &mysql.MySQLError{Number: 1146, Message: "Table 'db.x' doesn't exist"}, types.ErrGeneric},
		// 关键回归：长得像连接错误的**文本**不再决定分类（以前按子串猜）。
		{"text-lookalike", errors.New("dial tcp 127.0.0.1:3306: connect: connection refused"), types.ErrGeneric},
		// deadline 也满足 net.Error（Timeout()==true），但那是宿主时钟到了 → TIMEOUT，不是连不上。
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), types.ErrTimeout},
		// 取消不是超时：被打断与"我们等不及"在信封里必须是两句话（ADR-079）。
		{"canceled", fmt.Errorf("query: %w", context.Canceled), types.ErrCancelled},
	}
	for _, c := range cases {
		pe, ok := queryErr(c.err).(*types.PluginError)
		if !ok {
			t.Errorf("%s: 期望 *types.PluginError", c.name)
			continue
		}
		if pe.Code != c.want {
			t.Errorf("%s: code=%s，期望 %s", c.name, pe.Code, c.want)
		}
		if pe.Message != c.err.Error() {
			t.Errorf("%s: message 被改写为 %q", c.name, pe.Message)
		}
	}
}

// TestNormJSONSafe 结果值必须可 JSON 序列化（信封约束）。
func TestNormJSONSafe(t *testing.T) {
	// go-sql-driver 对文本列也返回 []byte：不能凭"是 []byte"判二进制。
	if got := norm([]byte("abc"), "VARCHAR"); got != "abc" {
		t.Errorf("文本列 []byte → string, got %v", got)
	}
	if got := norm([]byte{0x00, 0xFF, 0x80, 0xFE}, "BLOB"); func() bool { b, ok := types.DecodeBinaryValue(got); return ok && string(b) == "\x00\xff\x80\xfe" }() == false {
		t.Errorf("二进制列 []byte → {\"$b64\":...}, got %#v", got)
	}
	if got := norm(nil, ""); got != nil {
		t.Errorf("nil → nil, got %v", got)
	}
	if got := norm(int64(7), ""); got != int64(7) {
		t.Errorf("int64 passthrough, got %v", got)
	}
}

type fakeErr struct{ msg string }

func (e *fakeErr) Error() string { return e.msg }
