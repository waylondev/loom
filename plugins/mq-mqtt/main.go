// Command loom-plugin-mq-mqtt 是 MQTT 消息插件（M3 第一方驱动）。
//
// 能力：mq.consume / mq.publish。
//
// 调用语义（一次性有界，与 mq-kafka 同构）：
//   - consume 在 `--wait` 窗口内订阅主题、最多收 MaxMessages 条后返回一个信封；
//     窗口内无消息 → 返回空列表（合法结果，不是错误）；
//   - publish 向主题发布一条消息（可带 retain：订阅者上线即收到最后一条）。
//
// MQTT 与 Kafka 的本质差异（如实反映，不做虚假的 offset 抽象）：
//   - MQTT 是 pub/sub 广播模型，**没有 offset / partition / consumer-group 概念**；
//   - 消息投递保证由 QoS（0/1/2）决定，由 config 透传（qos）；
//   - 每条消息信封透传 qos/retain/dup（broker 实际投递值，不是订阅请求值）；
//     MQTT5 的 user properties **无法透传**：paho.mqtt.golang v1.5 只实现 3.1/3.1.1
//     （SetProtocolVersion 合法值 3、4），拿不到 v5 属性。这是如实缺口，不是静默丢弃。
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
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "mq"
	driver     = "mqtt"
	version    = "0.2.6"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）

	maxMessages = 1000
)

type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"` // ADR-041：能力 → draft-07 出参 schema
	// ADR-043：写路径与声明式边界由插件自述（宿主只做机制）。
	WriteCapabilities []string        `json:"write_capabilities,omitempty"`
	Boundaries        []manifestBound `json:"boundaries,omitempty"`
}

// manifestBound 是 manifest 里的一条边界声明（ADR-043）；结构与宿主 registry.Boundary 对齐。
type manifestBound struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
}

// conn 是单 instance 的 broker 描述（paho 客户端按调用建立连接）。
type conn struct {
	broker string // tcp://host:1883 或 ssl://host:8883
	qos    byte   // 0/1/2
	client string // client id
	user   string
	pass   string
	// TLS 证书材料（ADR-103）：只在实例显式给出时覆盖 paho 的默认 TLS 配置。
	// 缺省保持 paho 行为（ssl:// → 只用系统根、校验证书链与主机名），不静默放宽。
	caFile   string
	certFile string
	keyFile  string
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
		// 默认必须唯一：MQTT 同 client_id 再连会把前一条连接踢下线，而 agent 天然会
		// 并发调 consume/publish（一次调用一进程）。固定默认值会让两次并行调用互相
		// 顶掉（实测：真实时消费拿不到消息）。显式配置 client_id 则原样使用，
		// 便于按 client id 做 broker ACL。
		clientID = defaultClientID()
	}

	c := &conn{
		broker:   broker,
		qos:      qos,
		client:   clientID,
		user:     cfg.Params["username"],
		pass:     cfg.Params["password"],
		caFile:   cfg.Params["tls_ca"],
		certFile: cfg.Params["tls_cert"],
		keyFile:  cfg.Params["tls_key"],
	}

	// 证书材料先校验（契约问题在连 broker 之前就要判死，ADR-103）。
	opts, oErr := c.opts()
	if oErr != nil {
		return oErr
	}

	// 可达性探测：真连一次（失败 → CONNECT_FAILED，配错凭据在这一步暴露，而不是首次收发时）。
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

// defaultClientID 生成一次性 client id：前缀保留可读性，后缀随机避免并行调用互踢。
func defaultClientID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("loom-mqtt-%d", time.Now().UnixNano())
	}
	return "loom-mqtt-" + hex.EncodeToString(b[:])
}

// opts 构造 paho 客户端选项（安全层与凭据由 broker 形态决定，插件只透传）。
//
// 第二个返回值只在证书材料本身有问题时非空（BAD_ARGUMENT，fail-closed）：
// 给了 ca/cert/key 却连明文 broker，等于把 TLS 配置静默丢掉——那是最坏的一种"以为加密了"。
func (c *conn) opts() (*mqtt.ClientOptions, error) {
	opts := mqtt.NewClientOptions().AddBroker(c.broker).SetClientID(c.client)
	opts.SetConnectTimeout(5 * time.Second)
	opts.SetAutoReconnect(false)
	if c.user != "" {
		opts.SetUsername(c.user)
		opts.SetPassword(c.pass)
	}
	tcfg, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}
	if tcfg != nil {
		opts.SetTLSConfig(tcfg)
	}
	return opts, nil
}

// tlsSchemes 是 paho 认可的加密 scheme（tcp 是明文，不在其中）。
var tlsSchemes = map[string]bool{"ssl": true, "tls": true, "tcps": true, "mqtts": true}

// tlsConfig 依实例配置构造 TLS 配置；没有任何证书材料时返回 (nil, nil)，交回 paho 默认。
//
// 只做"把用户给的证书材料装进 TLS 配置"这一件事，不提供 skip-verify：跳过校验等于
// 把加密降级成"看起来加密"，与本项目的 fail-closed 口径冲突。
func (c *conn) tlsConfig() (*tls.Config, error) {
	if c.caFile == "" && c.certFile == "" && c.keyFile == "" {
		return nil, nil
	}
	u, err := url.Parse(c.broker)
	if err != nil || !tlsSchemes[strings.ToLower(u.Scheme)] {
		return nil, types.E(types.ErrBadArgument,
			"tls_ca/tls_cert/tls_key 要求 broker 使用加密 scheme（ssl:// / tls:// / tcps:// / mqtts://），当前为 "+c.broker)
	}
	if (c.certFile == "") != (c.keyFile == "") {
		return nil, types.E(types.ErrBadArgument, "tls_cert 与 tls_key 必须成对给出（只给一半无法完成握手）")
	}

	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}
	if c.caFile != "" {
		pem, err := os.ReadFile(c.caFile)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "tls_ca 读取失败："+err.Error())
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, types.E(types.ErrBadArgument, "tls_ca 不含 PEM 证书（该文件解析不出任何 CA）")
		}
		cfg.RootCAs = pool
	}
	if c.certFile != "" {
		pair, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "tls_cert/tls_key 加载失败："+err.Error())
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
//
// instanceID 是路由键（哪个实例）；params 键名与 manifest 入参 schema 一致
// （topic / max_messages / wait / value）。能力未实现 → SERVICE_NOT_AVAILABLE。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "mq.consume":
		return i.consume(ctx, instanceID, params)
	case "mq.publish":
		return i.publish(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// strParam 取字符串参数（缺省返回 ""）。
func strParam(params map[string]any, key string) string {
	v, _ := params[key].(string)
	return v
}

// intParam 取整数参数（缺省返回 0）。
func intParam(params map[string]any, key string) int {
	switch t := params[key].(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	default:
		return 0
	}
}

// parseWait 把 wait 字符串（如 "5s"）解析为 time.Duration；空 → 默认 5s。
func parseWait(s string) (time.Duration, error) {
	if s == "" {
		return 5 * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, types.E(types.ErrBadArgument, "wait 必须是合法正时长（如 5s/100ms）")
	}
	return d, nil
}

// parentCtxErr 区分"`--wait` 窗口用完"（空批是事实，返回 nil）与"宿主 `--timeout`/信号到了"
// （没跑完，不能报成功——ADR-078）。判定来自共享面（ADR-079），文案留在现场。
func parentCtxErr(ctx context.Context) error {
	switch types.CtxCode(ctx) {
	case types.ErrTimeout:
		return types.E(types.ErrTimeout, "consume window cut short by --timeout: batch incomplete")
	case types.ErrCancelled:
		return types.E(types.ErrCancelled, "consume cancelled by signal: batch incomplete")
	}
	return nil
}

// consume 订阅主题，在 wait 窗口内最多收 max_messages 条后返回（一次性有界）。
func (i *impl) consume(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := strParam(params, "topic")
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	max := intParam(params, "max_messages")
	if max <= 0 || max > maxMessages {
		max = maxMessages
	}
	wait, werr := parseWait(strParam(params, "wait"))
	if werr != nil {
		return nil, werr
	}

	opts, oErr := c.opts()
	if oErr != nil {
		return nil, oErr
	}
	cli := mqtt.NewClient(opts)
	token := cli.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrConnectFailed, connErrText(token.Error()))
	}
	defer cli.Disconnect(100)

	messages := []any{}
	// 用 channel 收消息；订阅成功后等待消息或超时。
	ch := make(chan mqtt.Message, max)
	handler := func(_ mqtt.Client, m mqtt.Message) {
		select {
		case ch <- m:
		default:
			// 满则丢弃（已收到上限，避免阻塞 broker 回调）
		}
	}
	subToken := cli.Subscribe(topic, c.qos, handler)
	if !subToken.WaitTimeout(5*time.Second) || subToken.Error() != nil {
		return nil, types.E(types.ErrGeneric, connErrText(token.Error()))
	}

	deadline := time.After(wait)
loop:
	for len(messages) < max {
		select {
		case m := <-ch:
			// 元数据按 MQTT 原值透传（ADR-037 同源原则）：qos/retain/dup 是 broker
			// 实际投递的属性，不是订阅时请求的属性——agent 据此才能分辨"上线补位的
			// retained 消息"与"实时推送"，以及"重复投递（QoS1/2 重发）"。
			messages = append(messages, map[string]any{
				"topic":     m.Topic(),
				"value":     base64.StdEncoding.EncodeToString(m.Payload()),
				"encoding":  "base64",
				"qos":       int(m.Qos()),
				"retain":    m.Retained(),
				"dup":       m.Duplicate(),
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			})
		case <-deadline:
			break loop
		case <-ctx.Done():
			// 宿主 `--timeout`/信号到了 ≠ `--wait` 用完：前者是"没跑完"，报成功等于宣称
			// "窗口里没有消息"，而窗口根本没走完（ADR-078）。
			if perr := parentCtxErr(ctx); perr != nil {
				return nil, perr
			}
			break loop
		}
	}
	// MQTT 无 offset：next_offset 退化为本批收到条数（不透明游标，宿主不解释）。
	// 语义上 MQTT 广播模型无持久游标可续读，故该值仅作观测。
	return map[string]any{"messages": messages, "next_offset": int64(len(messages))}, nil
}

// publish 向主题发布一条消息，返回 QoS 送达确认（无 partition/offset 概念，
// 与 Kafka 的 publish 结果不同——MQTT 无 partition，offset 填 0 占位）。
func (i *impl) publish(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := strParam(params, "topic")
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	// value 就是原文（ADR-099：宿主不替用户转码）。
	value := strParam(params, "value")
	opts, oErr := c.opts()
	if oErr != nil {
		return nil, oErr
	}
	cli := mqtt.NewClient(opts)
	token := cli.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrConnectFailed, connErrText(token.Error()))
	}
	defer cli.Disconnect(100)

	retain, _ := params["retain"].(bool)
	token = cli.Publish(topic, c.qos, retain, []byte(value))
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		return nil, types.E(types.ErrGeneric, connErrText(token.Error()))
	}
	return map[string]any{"partition": 0, "offset": 0, "retain": retain}, nil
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
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"mq.publish"},
		ConfigSchemas: map[string]json.RawMessage{
			"mq.consume": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic":        { "type": "string", "description": "订阅主题（支持通配 +/#）" },
					"max_messages": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 10 },
					"wait":         { "type": "string", "description": "消费等待窗（能力语义时限，如 5s/100ms）" }
				},
				"additionalProperties": false
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic":  { "type": "string", "description": "发布主题" },
					"value":  { "type": "string", "description": "消息载荷（UTF-8 原文，不做任何转码）" },
					"retain": { "type": "boolean", "description": "保留消息（订阅者上线即收到最后一条；MQTT 无历史回放，retained 是唯一补位手段）" }
				},
				"additionalProperties": false
			}`),
		},
		// ADR-041：出参 schema（能力签名自述，宿主 loom schema <service> 的 output 取此）。
		OutputSchemas: map[string]json.RawMessage{
			"mq.consume": json.RawMessage(`{
				"type": "object",
				"properties": {
					"messages":    { "type": "array", "items": {
						"type": "object",
						"properties": {
							"topic":     { "type": "string" },
							"value":     { "type": "string", "description": "base64 编码的消息载荷" },
							"encoding":  { "type": "string", "description": "恒为 base64（二进制不猜文本编码）" },
							"qos":       { "type": "integer", "description": "broker 实际投递的 QoS（0/1/2），不是订阅时请求的值" },
							"retain":    { "type": "boolean", "description": "true 表示这是 broker 补位的 retained 消息（订阅者上线即收到），不是实时推送" },
							"dup":       { "type": "boolean", "description": "true 表示 QoS1/2 重发造成的重复投递" },
							"timestamp": { "type": "string" }
						},
						"required": ["topic", "value", "encoding", "qos", "retain", "dup", "timestamp"]
					} },
					"next_offset": { "type": "integer", "description": "本批收到条数（MQTT 无持久游标，仅作观测）" }
				},
				"required": ["messages", "next_offset"]
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"properties": {
					"partition": { "type": "integer", "description": "恒 0：MQTT 无分区语义（不是 Kafka 的 partition）" },
					"offset":    { "type": "integer", "description": "恒 0：MQTT 无 offset/游标语义，不可当作续订起点" },
					"retain":    { "type": "boolean", "description": "本次发布是否请求 retained" }
				},
				"required": ["partition", "offset", "retain"]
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

// connErrText 原样转述客户端错误（N16：不写"mqtt connect failed"这种只有结论、没有原因的壳）。
func connErrText(err error) string {
	if err == nil {
		return "mqtt: no error detail from client"
	}
	return err.Error()
}
