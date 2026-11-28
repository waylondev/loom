package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/loom-cli/loom-sdk/types"
)

func TestParseBrokers(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"127.0.0.1:9092", []string{"127.0.0.1:9092"}},
		{"a:9092,b:9092", []string{"a:9092", "b:9092"}},
		{" a:9092 , b:9092 ; ", []string{"a:9092", "b:9092"}},
		{"", nil},
	}
	for _, c := range cases {
		got := parseBrokers(c.in)
		if len(got) != len(c.want) {
			t.Errorf("parseBrokers(%q)=%v want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseBrokers(%q)=%v want %v", c.in, got, c.want)
			}
		}
	}
}

// TestConnectMissingBrokers brokers 缺失 → BAD_ARGUMENT（exit 2），不是崩溃。
func TestConnectMissingBrokers(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	err := i.Connect(context.Background(), "demo", types.ConnConfig{})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("code=%v (want BAD_ARGUMENT)", err)
	}
}

// TestConnectUnreachable 真实拨号失败 → CONNECT_FAILED（宿主映射 exit 5）。
func TestConnectUnreachable(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := i.Connect(ctx, "demo", types.ConnConfig{
		Params:  map[string]string{"brokers": "127.0.0.1:1"},
		Timeout: 500 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("unreachable broker must fail connect")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrConnectFailed {
		t.Fatalf("code=%v (want CONNECT_FAILED)", err)
	}
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Errorf("error should name the broker: %v", err)
	}
}

// TestPublishRejectedWhenReadOnly WriteAllowed=false → READONLY_VIOLATION（05 §1.5）。
func TestPublishRejectedWhenReadOnly(t *testing.T) {
	i := &impl{conns: map[string]*conn{"demo": {brokers: []string{"127.0.0.1:9092"}}}}
	_, err := i.Publish(context.Background(), types.PublishRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Topic:           "events.new",
		Value:           []byte("x"),
	})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrReadOnlyViolation {
		t.Fatalf("code=%v (want READONLY_VIOLATION)", err)
	}
}

// TestUnknownInstance 未 Connect → UNKNOWN_INSTANCE（ADR-010 路由）。
func TestUnknownInstance(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Consume(context.Background(), types.ConsumeRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "nope"},
		Topic:           "t",
	})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("code=%v (want UNKNOWN_INSTANCE)", err)
	}
}

// TestTopicPrefix topic_prefix 生效（instance config，02 §4）。
func TestTopicPrefix(t *testing.T) {
	c := &conn{topicPrefix: "events."}
	if got := c.topicWith("new"); got != "events.new" {
		t.Errorf("topicWith=%q", got)
	}
	if got := c.topicWith("events.new"); got != "events.new" {
		t.Errorf("already-prefixed topic must not double-prefix: %q", got)
	}
	if got := c.topicWith(""); got != "" {
		t.Errorf("empty topic must stay empty: %q", got)
	}
}

// TestManifestContract manifest 自述契约（MQ 无 SQL → 不声明 sql_param）。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "mq" || m.Driver != "kafka" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	if m.Guard.SQLParam != "" {
		t.Error("mq capability must not declare guard.sql_param")
	}
	for _, c := range m.Capabilities {
		if !strings.HasPrefix(c, "mq.") {
			t.Errorf("capability %q must be mq.*", c)
		}
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("%q missing config_schemas (ADR-016)", c)
		}
	}
}
