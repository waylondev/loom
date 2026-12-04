package main

import (
	"errors"
	"testing"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/waylondev/loom/sdk/types"
)

// TestQueryErrAuthorization 锁死 MySQL 授权错误号与认证错误号的分界（ADR-066）。
func TestQueryErrAuthorization(t *testing.T) {
	denied := []uint16{1044, 1142, 1143, 1227}
	for _, n := range denied {
		e := &mysql.MySQLError{Number: n, Message: "Access denied"}
		if got := queryErr(e).(*types.PluginError).Code; got != types.ErrAuthorizationFailed {
			t.Errorf("%d → %s，期望 %s", n, got, types.ErrAuthorizationFailed)
		}
	}
	// 1045（access denied for user）是认证失败，不能归到授权。
	authFail := &mysql.MySQLError{Number: 1045, Message: "Access denied for user 'app'@'localhost' (using password: YES)"}
	if got := queryErr(authFail).(*types.PluginError).Code; got == types.ErrAuthorizationFailed {
		t.Errorf("1045 被误判为 AUTHORIZATION_FAILED")
	}
	if got := queryErr(errors.New("Error 1064: You have an error in your SQL syntax")).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("语法错误 → %s，期望 GENERIC", got)
	}
}
