package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/segmentio/kafka-go"
	"github.com/waylondev/loom/sdk/types"
)

// TestAuthzErr 锁死"读/写路径落到同一个错误码"（ADR-066）。
//
// 真实 broker 上曾经的现象：无权限写 → CONNECT_FAILED，无权限组 → GENERIC，
// agent 无法据此判断"是不是该换身份"。kafka-go 的哨兵值是唯一可靠判据，
// 因此这里断言的是 errors.Is 能命中（包括 fmt.Errorf 包装一层的形态）。
func TestAuthzErr(t *testing.T) {
	denied := []error{
		kafka.TopicAuthorizationFailed,
		kafka.GroupAuthorizationFailed,
		kafka.ClusterAuthorizationFailed,
		kafka.TransactionalIDAuthorizationFailed,
		kafka.BrokerAuthorizationFailed,
		kafka.DelegationTokenAuthorizationFailed,
	}
	for _, e := range denied {
		if !authzErr(e) {
			t.Errorf("%v 应判为授权失败", e)
		}
		// 包装一层仍然要能认出来（kafka-go 常在错误链里带上下文）。
		if !authzErr(fmt.Errorf("write messages: %w", e)) {
			t.Errorf("包装后的 %v 应判为授权失败", e)
		}
		if got := fail(types.ErrConnectFailed, e).(*types.PluginError).Code; got != types.ErrAuthorizationFailed {
			t.Errorf("%v 经 fail() → %s，期望 %s", e, got, types.ErrAuthorizationFailed)
		}
	}

	// 非授权错误保持调用点给的默认码，不被提升成 AUTHORIZATION_FAILED。
	other := errors.New("dial tcp 127.0.0.1:9092: connectex: No connection could be made")
	if authzErr(other) {
		t.Errorf("连接错误被误判为授权失败")
	}
	if got := fail(types.ErrConnectFailed, other).(*types.PluginError).Code; got != types.ErrConnectFailed {
		t.Errorf("连接错误经 fail() → %s，期望 CONNECT_FAILED", got)
	}
	// message 必须是驱动原文（I4）。
	if got := fail(types.ErrConnectFailed, other).(*types.PluginError).Message; got != other.Error() {
		t.Errorf("message 被改写为 %q", got)
	}
}
