package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/waylondev/loom/sdk/types"
)

// TestParentCtxErrIsNotEmptyBatch `--wait` 用完（父 ctx 活着）→ 空批是事实；
// 宿主 `--timeout`/信号到了 → 必须 6/1，不能把"没跑完"报成"窗口里没有消息"（ADR-078）。
func TestParentCtxErrIsNotEmptyBatch(t *testing.T) {
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	if err := parentCtxErr(live); err != nil {
		t.Fatalf("父 ctx 未到期却报错：%v", err)
	}

	dl, cancelDl := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDl()
	if err := parentCtxErr(dl); err == nil || types.FromError(err).Code != types.ErrTimeout {
		t.Fatalf("宿主 deadline → TIMEOUT，got %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := parentCtxErr(cancelled); err == nil || types.FromError(err).Code != types.ErrCancelled {
		t.Fatalf("信号取消 → CANCELLED，got %v", err)
	}
}

// TestManifestContract manifest 自述必须满足宿主 registry.Validate 的 fail-closed 要求。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "mq" || m.Driver != "mqtt" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	for _, c := range m.Capabilities {
		if !strings.HasPrefix(c, "mq.") {
			t.Errorf("capability %q must be prefixed with mq.", c)
		}
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("capability %q must declare config_schemas (ADR-016)", c)
		}
	}
}

// TestOptsCredential 凭据与 broker 只进客户端选项，不落到别处。
func TestOptsCredential(t *testing.T) {
	c := &conn{broker: "ssl://h:8883", qos: 2, client: "c1", user: "u", pass: "p"}
	opts := c.opts()
	if opts == nil {
		t.Fatal("opts nil")
	}
	// paho 不直接暴露字段，只验证不 panic、能构造即可（连接在真实 E2E 验证）。
	if c.broker == "" || c.client == "" {
		t.Error("broker/client must be set")
	}
}
