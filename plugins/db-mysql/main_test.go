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

// TestDSNPassedThroughUnchanged 断言用户 DSN 原样交给驱动（ADR-099）：
// 插件不追加/改写任何参数，多语句是否放行由用户 DSN 决定。
func TestDSNPassedThroughUnchanged(t *testing.T) {
	// 插件不再替用户开多语句：schema 必须把"需要用户在 DSN 显式打开"说清楚，
	// agent 才能自己修（否则它只会看到驱动的多语句报错而不知原因）。
	m := manifestJSON()
	for _, cap := range []string{"db.query", "db.write"} {
		sch := string(m.ConfigSchemas[cap])
		if !strings.Contains(sch, "multiStatements=true") {
			t.Fatalf("%s schema must state the multiStatements requirement, got %s", cap, sch)
		}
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

// TestTrimTablesCap 断言 db.schema 信封上限（ADR-102）：
// 超限按表截断、首表无论多大必留、总数如实、未超限不标截断。
func TestTrimTablesCap(t *testing.T) {
	big := strings.Repeat("x", schemaCapBytes/4)
	mk := func(names ...string) []any {
		out := make([]any, 0, len(names))
		for _, n := range names {
			out = append(out, map[string]any{
				"name":    n,
				"columns": []any{map[string]any{"name": "c", "type": big}},
			})
		}
		return out
	}

	// 4 张约 256 KiB 的表：只装得下 3 张，第 4 张必须被省略。
	kept, total, cut := trimTables(mk("t1", "t2", "t3", "t4"))
	if !cut || total != 4 || len(kept) != 3 {
		t.Fatalf("want kept=3 total=4 cut=true, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 未超限：不标截断。
	kept, total, cut = trimTables(mk("a"))
	if len(kept) != 1 || total != 1 || cut {
		t.Fatalf("no cut expected, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 空 schema：不崩、不标截断。
	kept, total, cut = trimTables(nil)
	if len(kept) != 0 || total != 0 || cut {
		t.Fatalf("empty schema, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}
}

// TestSchemaDeclaresTruncated db.schema 出参必须声明 truncated 并列入 required。
func TestSchemaDeclaresTruncated(t *testing.T) {
	out := string(manifestJSON().OutputSchemas["db.schema"])
	if !strings.Contains(out, `"truncated"`) || !strings.Contains(out, `["tables", "truncated"]`) {
		t.Fatalf("db.schema output schema must declare truncated, got %s", out)
	}
}

// 分离式凭据（ADR-141 的 login 场景）：mysql 的 DSN 是 user:pass@tcp(...)，
// 口令走密钥存处时这里把它拼成驱动能吃的 DSN，且不动用户的其它参数。
func TestApplySplitCredentials(t *testing.T) {
	got, err := applySplitCredentials(types.ConnConfig{
		DSN:    "alice@tcp(127.0.0.1:3306)/app?parseTime=true&multiStatements=true",
		Params: map[string]string{"password": "s3cr3t"},
	})
	if err != nil {
		t.Fatalf("applySplitCredentials: %v", err)
	}
	mc, err := mysql.ParseDSN(got)
	if err != nil {
		t.Fatalf("ParseDSN(%q): %v", got, err)
	}
	if mc.User != "alice" || mc.Passwd != "s3cr3t" || mc.DBName != "app" || !mc.ParseTime || !mc.MultiStatements {
		t.Fatalf("拼出来的 DSN 不对: %+v (%s)", mc, got)
	}
	if strings.Contains(got, "s3cr3t") == false {
		t.Fatalf("口令没进去: %s", got)
	}
	// DSN 已带口令：不覆盖；并且原字符串原样返回（不让 FormatDSN 改写用户写的东西）
	orig := "alice:pw@tcp(h:3306)/app?loc=UTC"
	got2, err := applySplitCredentials(types.ConnConfig{DSN: orig, Params: map[string]string{"password": "other"}})
	if err != nil || got2 != orig {
		t.Fatalf("已带口令时应原样返回: %q (%v)", got2, err)
	}
	// DSN 没写 user → 用 params 补（DSN 写了则以 DSN 为准，见上一条）
	got3, err := applySplitCredentials(types.ConnConfig{
		DSN: "tcp(h:3306)/app", Params: map[string]string{"user": "alice"},
	})
	if err != nil {
		t.Fatalf("applySplitCredentials: %v", err)
	}
	if mc3, _ := mysql.ParseDSN(got3); mc3.User != "alice" {
		t.Errorf("user 补空缺失败: %q", mc3.User)
	}
}
