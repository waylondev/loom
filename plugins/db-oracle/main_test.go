package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestManifestContract manifest 自述必须满足宿主 registry.Validate 的 fail-closed 要求。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "db" || m.Driver != "oracle" {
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

// TestQueryErrClassify 错误分类按 ORA 错误号（ADR-076），原文保真。
func TestQueryErrClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want types.ErrorCode
	}{
		{"tns-no-listener", &fakeErr{"ORA-12541: TNS:no listener"}, types.ErrConnectFailed},
		{"no-privilege", &fakeErr{"ORA-01031: insufficient privileges"}, types.ErrAuthorizationFailed},
		{"bad-password", &fakeErr{"ORA-01017: invalid username/password; logon denied"}, types.ErrConnectFailed},
		{"table-not-exist", &fakeErr{"ORA-00942: table or view does not exist"}, types.ErrGeneric},
		// 关键回归：长得像连接错误的**文本**不再决定分类（以前按 "connection"/"tns:" 子串猜）。
		{"text-lookalike", &fakeErr{"dial tcp 127.0.0.1:1521: connect: connection refused"}, types.ErrGeneric},
		// deadline 也满足 net.Error（Timeout()==true），但那是宿主时钟到了 → TIMEOUT。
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
	if got := norm([]byte("abc"), "VARCHAR2"); got != "abc" {
		t.Errorf("文本列 []byte → string, got %v", got)
	}
	// 二进制列（ADR-084）：任意字节必须无损进 JSON——0xFF 直接转字符串会变 U+FFFD。
	if b, ok := types.DecodeBinaryValue(norm([]byte{0x00, 0xFF, 0x80, 0xFE}, "RAW")); !ok || string(b) != "\x00\xff\x80\xfe" {
		t.Errorf("二进制列 []byte → {\"$b64\":...}, got %#v", norm([]byte{0x00, 0xFF, 0x80, 0xFE}, "RAW"))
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
