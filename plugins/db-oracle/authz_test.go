package main

import (
	"errors"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestQueryErrAuthorization 锁死 Oracle ORA-01031 与连接/认证类错误的分界（ADR-066）。
func TestQueryErrAuthorization(t *testing.T) {
	cases := []struct {
		msg  string
		want types.ErrorCode
	}{
		{"ORA-01031: insufficient privileges", types.ErrAuthorizationFailed},
		{"ORA-01031: insufficient privileges\nORA-06512: at line 1", types.ErrAuthorizationFailed},
		// ORA-01017 是用户名/口令错误 → 认证失败，不属于授权。
		{"ORA-01017: invalid username/password; logon denied", types.ErrConnectFailed},
		{"ORA-01031", types.ErrAuthorizationFailed},
	}
	for _, c := range cases {
		if got := queryErr(errors.New(c.msg)).(*types.PluginError).Code; got != c.want {
			t.Errorf("%q → %s，期望 %s", c.msg, got, c.want)
		}
	}
}
