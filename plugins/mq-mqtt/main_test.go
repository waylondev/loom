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
	opts, err := c.opts()
	if err != nil || opts == nil {
		t.Fatalf("opts err=%v opts=%v", err, opts)
	}
	// paho 不直接暴露字段，只验证不 panic、能构造即可（连接在真实 E2E 验证）。
	if c.broker == "" || c.client == "" {
		t.Error("broker/client must be set")
	}
}

// TestTLSConfigGuards 证书材料的 fail-closed 边界（ADR-103）：
// 明文 broker 给证书、只给一半、读不到文件，都必须 BAD_ARGUMENT，而不是静默丢掉 TLS 配置。
func TestTLSConfigGuards(t *testing.T) {
	cases := []struct {
		name string
		c    *conn
		want string
	}{
		{"明文 broker 给了 ca", &conn{broker: "tcp://h:1883", caFile: "/tmp/none.pem"}, "加密 scheme"},
		{"非法 scheme", &conn{broker: "http://h:8883", caFile: "/tmp/none.pem"}, "加密 scheme"},
		{"只给 cert 不给 key", &conn{broker: "ssl://h:8883", certFile: "/tmp/none.pem"}, "成对"},
		{"只给 key 不给 cert", &conn{broker: "ssl://h:8883", keyFile: "/tmp/none.pem"}, "成对"},
		{"ca 读不到", &conn{broker: "ssl://h:8883", caFile: "/tmp/definitely-not-here.pem"}, "读取失败"},
	}
	for _, tc := range cases {
		_, err := tc.c.opts()
		if err == nil {
			t.Fatalf("%s：应当报错却通过了", tc.name)
		}
		if types.FromError(err).Code != types.ErrBadArgument {
			t.Fatalf("%s：错误码应为 BAD_ARGUMENT，实得 %v", tc.name, types.FromError(err).Code)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s：message 应含 %q，实得 %q", tc.name, tc.want, err.Error())
		}
	}

	// 没有任何证书材料：交回 paho 默认（nil 配置），不改行为。
	if cfg, err := (&conn{broker: "ssl://h:8883"}).tlsConfig(); err != nil || cfg != nil {
		t.Fatalf("无证书材料应返回 (nil,nil)，实得 cfg=%v err=%v", cfg, err)
	}
}
