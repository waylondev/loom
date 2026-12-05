package main

import (
	"errors"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestClassifyAuthorization 锁死"授权拒绝"与"认证失败"的边界（ADR-066）：
// NOPERM 是 AUTH 成功之后的权限不足，agent 应换身份而不是重试；
// NOAUTH / WRONGPASS 是认证失败，换凭据才有用（归 CONNECT_FAILED）。
//
// ADR-076 之后判定只看**服务端错误类型 + 前缀**，所以这里用 redisErr 造错误，
// 而不是 errors.New：真实链路上 Redis 的报错都是 redis.Error。
func TestClassifyAuthorization(t *testing.T) {
	cases := []struct {
		err  error
		want types.ErrorCode
	}{
		{redisErr("NOPERM this user has no permissions to run the 'get' command"), types.ErrAuthorizationFailed},
		{redisErr("NOPERM this user has no permissions to access one of the keys used as arguments"), types.ErrAuthorizationFailed},
		{redisErr("WRONGPASS invalid username-password pair or user is disabled."), types.ErrConnectFailed},
		{redisErr("NOAUTH Authentication required."), types.ErrConnectFailed},
		{redisErr("ERR unknown command 'FOO'"), types.ErrGeneric},
		{redisErr("WRONGTYPE Operation against a key holding the wrong kind of value"), types.ErrGeneric},
	}
	for _, c := range cases {
		env, ok := classify(c.err).(*types.PluginError)
		if !ok {
			t.Fatalf("%q: 期望 *types.PluginError", c.err)
		}
		if env.Code != c.want {
			t.Errorf("%q: code=%s 期望 %s", c.err, env.Code, c.want)
		}
		if env.Message != c.err.Error() {
			t.Errorf("%q: message 被改写为 %q（I4 要求原文保真）", c.err, env.Message)
		}
	}
}

// TestClassifyIgnoresTextOnPlainErrors 非服务端错误不看文本（ADR-076）：
// 以前任何写着 NOPERM 的 error 都会被判成授权拒绝。
func TestClassifyIgnoresTextOnPlainErrors(t *testing.T) {
	if got := classify(errors.New("parse NOPERM: bad dsn")).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("普通错误被按文本误判为 %s", got)
	}
}
