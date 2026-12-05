package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/waylondev/loom/sdk/types"
)

// TestQueryErrAuthorization 锁死 PG 侧 42501 与认证类错误的分界（ADR-066）。
func TestQueryErrAuthorization(t *testing.T) {
	// 42501 insufficient_privilege：认证已成功，是 GRANT/RLS 拒绝。
	denied := &pgconn.PgError{Code: "42501", Message: "permission denied for table orders", Severity: "ERROR"}
	if got := queryErr("query", denied).(*types.PluginError).Code; got != types.ErrAuthorizationFailed {
		t.Errorf("42501 → %s，期望 %s", got, types.ErrAuthorizationFailed)
	}
	// 原文保真：message 就是 pgx 给的文本，不加前缀。
	if got := queryErr("query", denied).(*types.PluginError).Message; got != denied.Error() {
		t.Errorf("message 被改写为 %q", got)
	}

	// 28P01 invalid_password 是**认证**失败，不能被归到授权。
	authFail := &pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "app"`}
	if got := queryErr("query", authFail).(*types.PluginError).Code; got == types.ErrAuthorizationFailed {
		t.Errorf("28P01 被误判为 AUTHORIZATION_FAILED")
	}

	// 普通错误仍归 GENERIC。
	if got := queryErr("query", errors.New(`syntax error at or near "slect"`)).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("语法错误 → %s，期望 GENERIC", got)
	}
}

// TestQueryErrConnect 连接层判定只用驱动类型（ADR-076），不猜文本。
func TestQueryErrConnect(t *testing.T) {
	// pgx 自己的判断：网络层出错、请求还没写出去。
	connect := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	if got := queryErr("query", connect).(*types.PluginError).Code; got != types.ErrConnectFailed {
		t.Errorf("net.OpError → %s，期望 CONNECT_FAILED", got)
	}
	if got := queryErr("query", connect).(*types.PluginError).Message; got != connect.Error() {
		t.Errorf("message 被改写为 %q", got)
	}
	// 28P01 认证失败归 CONNECT_FAILED（换身份才会好，但语义是连不上）。
	authFail := &pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "app"`}
	if got := queryErr("query", authFail).(*types.PluginError).Code; got != types.ErrConnectFailed {
		t.Errorf("28P01 → %s，期望 CONNECT_FAILED", got)
	}
	// 关键回归：文本里带 "connection" 的普通错误不再被当成连接失败。
	lookalike := errors.New(`syntax error at or near "connection"`)
	if got := queryErr("query", lookalike).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("文本相似的语义错 → %s，期望 GENERIC", got)
	}
	// deadline 也满足 net.Error（Timeout()==true），但那是宿主时钟到了 → TIMEOUT，不是连不上。
	deadline := fmt.Errorf("query: %w", context.DeadlineExceeded)
	if got := queryErr("query", deadline).(*types.PluginError).Code; got != types.ErrTimeout {
		t.Errorf("DeadlineExceeded → %s，期望 TIMEOUT", got)
	}
	// 取消不是超时：Ctrl-C 打断与"我们自己等不及"必须是两句话（ADR-079）。
	cancelled := fmt.Errorf("query: %w", context.Canceled)
	if got := queryErr("query", cancelled).(*types.PluginError).Code; got != types.ErrCancelled {
		t.Errorf("Canceled → %s，期望 CANCELLED", got)
	}
}
