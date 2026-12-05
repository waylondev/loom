package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/segmentio/kafka-go"
	"github.com/waylondev/loom/sdk/types"
)

// TestRetriableErr 锁死"broker 暂时没就绪"这一类错误的归类（ADR-075）。
//
// 真实现象：新建 KRaft broker 首次组消费 → `[15] Group Coordinator Not Available`，
// 信封是 GENERIC(1)，message 是对的但类别是错的：agent 看不出"等一下重试就有用"。
// 修复后归 CONNECT_FAILED(5)（03 §3.1 的语义就是"重试有意义"），原文一个字不改。
func TestRetriableErr(t *testing.T) {
	retriable := []error{
		kafka.GroupCoordinatorNotAvailable,
		kafka.NotCoordinatorForGroup,
		kafka.GroupLoadInProgress,
		kafka.LeaderNotAvailable,
		kafka.NotLeaderForPartition,
		kafka.PreferredLeaderNotAvailable,
		kafka.NotController,
		kafka.NotEnoughReplicas,
		kafka.NotEnoughReplicasAfterAppend,
	}
	for _, e := range retriable {
		if !retriableErr(e) {
			t.Errorf("%v 应判为可重试", e)
		}
		if !retriableErr(fmt.Errorf("describe groups: %w", e)) {
			t.Errorf("包装后的 %v 仍应判为可重试", e)
		}
		pe := fail(types.ErrGeneric, e).(*types.PluginError)
		if pe.Code != types.ErrConnectFailed {
			t.Errorf("%v 经 fail() → %s，期望 %s", e, pe.Code, types.ErrConnectFailed)
		}
		if pe.Message != e.Error() {
			t.Errorf("%v 的 message 被改写为 %q（I4 要求原文）", e, pe.Message)
		}
	}
}

// TestSemanticErrorsStayGeneric 是不做"通用可重试分类器"的边界（用户口径：
// 语法/语义错是目标系统的事，如实留 GENERIC，不包装成"服务抖动"）。
//
// kafka-go 的 `Error.Temporary()` 会把 UnknownTopicOrPartition(3)、InvalidMessage(1)
// 也算进 retriable——那些重试不会变好，所以本插件**有意不用它**。
func TestSemanticErrorsStayGeneric(t *testing.T) {
	semantic := []error{
		kafka.UnknownTopicOrPartition,
		kafka.InvalidMessage,
		kafka.InvalidRequest,
		kafka.RecordListTooLarge,
	}
	for _, e := range semantic {
		if retriableErr(e) {
			t.Errorf("%v 是语义错，不该被判成可重试", e)
		}
		if pe := fail(types.ErrGeneric, e).(*types.PluginError); pe.Code != types.ErrGeneric {
			t.Errorf("%v 经 fail() → %s，期望保持 GENERIC", e, pe.Code)
		}
	}
	// 非 kafka.Error 的错误（含裸 errors.New 与驱动别的错）同样不动。
	other := errors.New("topic 无分区: nothing")
	if retriableErr(other) {
		t.Error("非 kafka.Error 被误判为可重试")
	}
	if pe := fail(types.ErrGeneric, other).(*types.PluginError); pe.Code != types.ErrGeneric {
		t.Errorf("普通错误经 fail() → %s，期望 GENERIC", pe.Code)
	}
}

// TestFailDoesNotRewrap 已分类的 PluginError 原样上行（错误只处理一次）。
//
// 真机踩到过：probeGroupAccess 把 describeGroups 的分类结果又套了一层 fail，
// 于是 15 → CONNECT_FAILED 被打回 GENERIC(1)，message 还多出 "CONNECT_FAILED: " 前缀。
func TestFailDoesNotRewrap(t *testing.T) {
	inner := types.E(types.ErrConnectFailed, kafka.GroupCoordinatorNotAvailable.Error())
	pe := fail(types.ErrGeneric, inner).(*types.PluginError)
	if pe.Code != types.ErrConnectFailed {
		t.Errorf("二次包装把 %s 降成 %s", types.ErrConnectFailed, pe.Code)
	}
	if want := kafka.GroupCoordinatorNotAvailable.Error(); pe.Message != want {
		t.Errorf("message 被改写为 %q，期望原文 %q", pe.Message, want)
	}
}

// TestAuthzBeatsRetriable 授权判定在前：两类集合不重叠，但顺序必须钉住，
// 否则将来给 retriable 加码时可能吞掉授权拒绝（那会变成"重试也没用"的误导）。
func TestAuthzBeatsRetriable(t *testing.T) {
	for _, e := range []error{kafka.GroupAuthorizationFailed, kafka.TopicAuthorizationFailed} {
		if retriableErr(e) {
			t.Errorf("%v 不该同时被算作可重试", e)
		}
		if pe := fail(types.ErrGeneric, e).(*types.PluginError); pe.Code != types.ErrAuthorizationFailed {
			t.Errorf("%v 经 fail() → %s，期望 AUTHORIZATION_FAILED", e, pe.Code)
		}
	}
}
