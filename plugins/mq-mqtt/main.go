// Command loom-plugin-mq-mqtt 是 MQTT 消息插件（M3 第一方驱动）。
//
// 能力：mq.consume / mq.publish。
//
// 调用语义（一次性有界，与 mq-kafka 同构）：
//   - consume 在 `--wait` 窗口内订阅主题、最多收 MaxMessages 条后返回一个信封；
//     窗口内无消息 → 返回空列表（合法结果，不是错误）；
//   - publish 向主题发布一条消息。
//
// MQTT 与 Kafka 的本质差异（如实反映，不做虚假的 offset 抽象）：
//   - MQTT 是 pub/sub 广播模型，**没有 offset / partition / consumer-group 概念**；
//   - 消息投递保证由 QoS（0/1/2）决定，由 config 透传（qos）；
//   - 因此 ConsumeResult.NextOffset 退化为"本批收到条数"的观测值——它仍是
//     不透明游标（宿主不解释），但语义上 MQTT 无持久游标可续读（断线重连后
//     只会收到新消息，历史消息由 broker 的 retained 决定）。
//
// 权限由 MQTT broker 的 ACL（用户名/密码、topic 授权）决定，插件与宿主不判授权。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
)

const (
	kind       = "mq"
	driver     = "mqtt"
	version    = "0.1.0"
	sdkVersion = "0.1.0"

	maxMessages = 1000
)

type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
}

// conn 是单 instance 的 broker 描述（paho 客户端按调用建立连接）。
type conn struct {
	broker string // tcp://host:1883 或 ssl://host:8883
	qos    byte   // 0/1/2
	client string // client id
	user   string
	pass   string
}

type impl struct {
	mu    sync.Mutex
	conns map[string]*conn
}

func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no mq connection for instance "+instanceID)
	}
	return c, nil
}

// Connect 校验并登记 per-instance broker 参数（含可达性探测）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	broker := cfg.Params["broker"]
	if broker == "" {
		broker = cfg.DSN
	}
	if broker == "" {
		return types.E(types.ErrBadArgument, "broker 必须配置（instance config broker 或 dsn，如 tcp://host:1883）")
	}
	qos := byte(1)
	if v := cfg.Params["qos"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 2 {
			return types.E(types.ErrBadArgument, "qos 必须是 0/1/2")
		}
		qos = byte(n)
	}
	clientID := cfg.Params["client_id"]
	if clientID == "" {
		clientID = "loom-mqtt"
	}

	c := &conn{
		broker: broker,
		qos:    qos,
		client: clientID,
		user:   cfg.Params["username"],
		pass:   cfg.Params["password"],
	}

	// 可达性探测：真连一次（失败 → CONNECT_FAILED，配错凭据在此暴露而非首次收发）。
	opts := c.opts()
	cli := mqtt.NewClient(opts)
	token := cli.Connect()
	if !token.WaitTimeout(5 * time.Second) {
		return types.E(types.ErrConnectFailed, "mqtt connect timeout")
	}
	if err := token.Error(); err != nil {
		return types.E(types.ErrConnectFailed, err.Error())
	}
	cli.Disconnect(100)

	i.mu.Lock()
	defer i.mu.Unlock()
	i.conns[instanceID] = c
	return nil
}

// opts 构造 paho 客户端选项（安全层与凭据由 broker 形态决定，插件只透传）。
func (c *conn) opts() *mqtt.ClientOptions {
	opts := mqtt.NewClientOptions().AddBroker(c.broker).SetClientID(c.client)
	opts.SetConnectTimeout(5 * time.Second)
	opts.SetAutoReconnect(false)
	if c.user != "" {
		opts.SetUsername(c.user)
		opts.SetPassword(c.pass)
	}
	return opts
}

// Consume 订阅主题，在 wait 窗口内最多收 MaxMessages 条后返回（一次性有界）。
func (i *impl) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if req.Topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	max := req.MaxMessages
	if max <= 0 || max > maxMessages {
		max = maxMessages
	}
	wait := req.Wait
	if wait <= 0 {
		wait = 5 * time.Second
	}

	cli := mqtt.NewClient(c.opts())
	token := cli.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrConnectFailed, "mqtt connect failed")
	}
	defer cli.Disconnect(100)

	out := &types.ConsumeResult{Messages: []types.Msg{}}
	// 用 channel 收消息；订阅成功后等待消息或超时。
	ch := make(chan mqtt.Message, max)
	handler := func(_ mqtt.Client, m mqtt.Message) {
		select {
		case ch <- m:
		default:
			// 满则丢弃（已收到上限，避免阻塞 broker 回调）
		}
	}
	subToken := cli.Subscribe(req.Topic, c.qos, handler)
	if !subToken.WaitTimeout(5*time.Second) || subToken.Error() != nil {
		return nil, types.E(types.ErrGeneric, "mqtt subscribe failed")
	}

	deadline := time.After(wait)
loop:
	for len(out.Messages) < max {
		select {
		case m := <-ch:
			out.Messages = append(out.Messages, types.Msg{
				Key:       []byte(m.Topic()),
				Value:     m.Payload(),
				Timestamp: time.Now().UTC(),
			})
		case <-deadline:
			break loop
		case <-ctx.Done():
			break loop
		}
	}
	// MQTT 无 offset：NextOffset 退化为本批收到条数（不透明游标，宿主不解释）。
	// 语义上 MQTT 广播模型无持久游标可续读，故该值仅作观测。
	out.NextOffset = int64(len(out.Messages))
	return out, nil
}

// Publish 向主题发布一条消息，返回 QoS 送达确认（无 partition/offset 概念，
// 与 Kafka 的 PublishResult 不同——MQTT 无 partition，offset 填 0 占位）。
func (i *impl) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if req.Topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	cli := mqtt.NewClient(c.opts())
	token := cli.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrConnectFailed, "mqtt connect failed")
	}
	defer cli.Disconnect(100)

	token = cli.Publish(req.Topic, c.qos, false, req.Value)
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrGeneric, "mqtt publish failed")
	}
	return &types.PublishResult{Partition: 0, Offset: 0}, nil
}

func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.conns, instanceID)
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		fmt.Println(string(mustJSON(manifestJSON())))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conns: map[string]*conn{}}})
}

func manifestJSON() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"mq.consume", "mq.publish",
		},
		ConfigSchemas: map[string]json.RawMessage{
			"mq.consume": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic": { "type": "string", "description": "订阅主题（支持通配 +/#）" }
				},
				"additionalProperties": false
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic": { "type": "string", "description": "发布主题" },
					"value": { "type": "string", "description": "消息载荷" }
				},
				"additionalProperties": false
			}`),
		},
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "manifest marshal:", err)
		os.Exit(1)
	}
	return b
}
