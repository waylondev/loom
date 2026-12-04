package main

import (
	"errors"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestClassifyAuthorization 锁死"授权拒绝"与"认证失败"的边界（ADR-066）：
// NOPERM 是 AUTH 成功之后的权限不足，agent 应换身份而不是重试；WRONGPASS/NOAUTH 是认证失败。
func TestClassifyAuthorization(t *testing.T) {
	cases := []struct {
		msg  string
		want types.ErrorCode
	}{
		{"NOPERM this user has no permissions to run the 'get' command", types.ErrAuthorizationFailed},
		{"NOPERM this user has no permissions to access one of the keys used as arguments", types.ErrAuthorizationFailed},
		{"WRONGPASS invalid username-password pair or user is disabled.", types.ErrGeneric},
		{"NOAUTH Authentication required.", types.ErrGeneric},
		{"ERR unknown command 'FOO'", types.ErrGeneric},
	}
	for _, c := range cases {
		err := classify(errors.New(c.msg))
		env, ok := err.(*types.PluginError)
		if !ok {
			t.Fatalf("%q: 期望 *types.PluginError，得到 %T", c.msg, err)
		}
		if env.Code != c.want {
			t.Errorf("%q: code=%s 期望 %s", c.msg, env.Code, c.want)
		}
		if env.Message != c.msg {
			t.Errorf("%q: message 被改写为 %q（I4 要求原文保真）", c.msg, env.Message)
		}
	}
}
