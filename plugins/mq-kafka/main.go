// Command loom-plugin-mq-kafka 是 Kafka 消息插件（M3 第一方驱动）。
//
// 能力：mq.consume / mq.publish。
//
// 调用语义（一次性有界）：
//   - consume 在 `--wait` 窗口内最多取 MaxMessages 条后**返回一个信封**，不做长驻流；
//     窗口内无消息 → 返回空列表（合法结果，不是错误）；
//   - publish 返回 partition + offset。
//
// 权限由 Kafka ACL（按 topic/group 授权）决定，插件与宿主都不做二次授权判定。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/segmentio/kafka-go/sasl/scram"
)

const (
	kind       = "mq"
	driver     = "kafka"
	version    = "0.1.0"
	sdkVersion = "0.1.0"

	// 单次消费条数上限（05 §3.6；宿主也校验 1..1000，这里是插件侧的第二道）
	maxMessages = 1000
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
}

// conn 是单 instance 的集群描述（Kafka 无长连接语义：Reader/Conn 按调用建立）。
type conn struct {
	brokers     []string
	group       string
	topicPrefix string
	partition   int
	// dialer 承载安全层（TLS / SASL）。Consume 与 Publish 共用它，
	// 保证"能连上"和"能收发"走同一套凭据（ADR-034）。
	dialer *kafka.Dialer
}

// impl 是 mq 能力实现（通配实例 "*"）。
type impl struct {
	mu    sync.Mutex
	conns map[string]*conn
}

// Connect 校验并登记 per-instance 集群参数（含可达性探测）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	brokers := parseBrokers(cfg.Params["brokers"])
	if len(brokers) == 0 {
		brokers = parseBrokers(cfg.DSN)
	}
	if len(brokers) == 0 {
		return types.E(types.ErrBadArgument,
			"brokers 必须配置（instance config brokers，逗号分隔或 YAML 列表）")
	}
	part := 0
	if v := cfg.Params["partition"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return types.E(types.ErrBadArgument, "partition 必须是非负整数")
		}
		part = n
	}
	// 可达性探测：与第一个 broker 建连（失败 → CONNECT_FAILED，E 结尾的码由宿主映射 exit 5）
	// 探测走同一个 dialer，因此 TLS 握手与 SASL 鉴权也在这一步被真实验证——
	// 配错密码不会拖到第一次收发才暴露。
	d, err := buildDialer(cfg)
	if err != nil {
		return err
	}
	c, err := d.DialContext(ctx, "tcp", brokers[0])
	if err != nil {
		return types.E(types.ErrConnectFailed, err.Error())
	}
	_ = c.Close()

	i.mu.Lock()
	defer i.mu.Unlock()
	i.conns[instanceID] = &conn{
		brokers:     brokers,
		group:       cfg.Params["group"],
		topicPrefix: cfg.Params["topic_prefix"],
		partition:   part,
		dialer:      d,
	}
	return nil
}

// buildDialer 按 instance config 构造带安全层的 dialer（ADR-034）。
//
// 归属裁决（02 §2.3 第 1 问）：SASL/TLS 只对 Kafka 成立 → 属**插件**知识，
// 宿主源码不出现 sasl/tls 字样。机制实现由三方库提供（kafka-go/sasl），
// 插件不复刻。sasl_password 里若写 `@name`，那是宿主已解析后的明文
// （凭据引用解析属宿主，ADR-003/T9）。
func buildDialer(cfg types.ConnConfig) (*kafka.Dialer, error) {
	d := &kafka.Dialer{Timeout: cfg.Timeout}

	// ---- TLS ----
	switch mode := strings.ToLower(strings.TrimSpace(cfg.Params["tls"])); mode {
	case "", "false", "0", "off":
		// 明文（内网/本地 broker）
	case "true", "on", "1", "require":
		d.TLS = &tls.Config{}
	case "skip-verify":
		// 仅用于自签证书的联调环境；生产应配 tls_ca
		d.TLS = &tls.Config{InsecureSkipVerify: true}
	default:
		return nil, types.E(types.ErrBadArgument,
			"tls 必须是 true/false/skip-verify 之一，收到 "+mode)
	}
	if d.TLS != nil {
		if caPath := strings.TrimSpace(cfg.Params["tls_ca"]); caPath != "" {
			pem, rerr := os.ReadFile(caPath)
			if rerr != nil {
				return nil, types.E(types.ErrBadArgument, rerr.Error())
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, types.E(types.ErrBadArgument, "tls_ca 不含有效 PEM 证书: "+caPath)
			}
			d.TLS.RootCAs = pool
		}
	}

	// ---- SASL ----
	mech := strings.ToLower(strings.TrimSpace(cfg.Params["sasl_mechanism"]))
	if mech == "" {
		return d, nil // 无 SASL（PLAINTEXT / SSL）
	}
	user := cfg.Params["sasl_user"]
	pass := cfg.Params["sasl_password"]
	if user == "" || pass == "" {
		return nil, types.E(types.ErrCredentialNotFound,
			"sasl_mechanism="+mech+" 需要同时提供 sasl_user 与 sasl_password")
	}
	switch mech {
	case "plain":
		d.SASLMechanism = plain.Mechanism{Username: user, Password: pass}
	case "scram-sha-256":
		m, merr := scram.Mechanism(scram.SHA256, user, pass)
		if merr != nil {
			return nil, types.E(types.ErrBadArgument, merr.Error())
		}
		d.SASLMechanism = m
	case "scram-sha-512":
		m, merr := scram.Mechanism(scram.SHA512, user, pass)
		if merr != nil {
			return nil, types.E(types.ErrBadArgument, merr.Error())
		}
		d.SASLMechanism = m
	default:
		return nil, types.E(types.ErrBadArgument,
			"sasl_mechanism 必须是 plain / scram-sha-256 / scram-sha-512 之一，收到 "+mech)
	}
	return d, nil
}

// parseBrokers 解析 brokers（逗号/分号分隔；容忍空项与空格）。
func parseBrokers(s string) []string {
	out := []string{}
	for _, p := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' '
	}) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// get 取 instance 配置（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no config for instance "+instanceID)
	}
	return c, nil
}

// readerConfig 组装单次消费的 Reader 配置。
//
// 位置**完全由入参决定**，插件不替调用方选路线：
//   - 给了 group（入参优先于 instance 默认组）→ 走 broker 组位置，StartOffset 只是
//     组内无 committed 时的 fallback（kafka-go 的既有语义，不在这里改写）；
//   - 给了 offset → 显式绝对值起点（per-partition）；
//   - 都没给 → kafka.FirstOffset（分区最早可用）。
//
// 抽成纯函数是为了能单测这层"谁覆盖谁"，不必起真实 broker。
func readerConfig(c *conn, topic, groupOverride string, offset *int64, wait time.Duration) kafka.ReaderConfig {
	group := c.group
	if groupOverride != "" {
		group = groupOverride
	}
	start := kafka.FirstOffset
	if offset != nil {
		start = *offset
	}
	cfg := kafka.ReaderConfig{
		Brokers:     c.brokers,
		GroupID:     group,
		Topic:       topic,
		MinBytes:    1,
		MaxBytes:    1 << 20,
		MaxWait:     minDuration(wait, 500*time.Millisecond),
		StartOffset: start,
		Dialer:      c.dialer, // 安全层与探测一致（ADR-034）
	}
	if group == "" {
		cfg.Partition = c.partition // 无组 = 单分区直读
	}
	return cfg
}

// nextCursor 计算回给调用方的不透明游标：有消息取最后一条 +1，
// 空批回显请求起点，起点未指定则 -1（无明确位置）。宿主不解释这个值。
func nextCursor(reqOffset *int64, lastOffset int64, got int) int64 {
	if got > 0 {
		return lastOffset + 1
	}
	if reqOffset != nil {
		return *reqOffset
	}
	return -1
}

// Consume 在 wait 窗口内最多取 MaxMessages 条（ADR-009 一次性有界）。
func (i *impl) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(req.Topic)
	if topic == "" {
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

	cfg := readerConfig(c, topic, req.Group, req.Offset, wait)
	r := kafka.NewReader(cfg)
	defer r.Close()

	readCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	// next 是回给调用方的不透明游标：本批最后一条 +1；空批回显起点，未指定则 -1。
	var lastOffset int64
	out := &types.ConsumeResult{Messages: []types.Msg{}}
	consumed := []kafka.Message{}
	for len(out.Messages) < max {
		m, rerr := r.ReadMessage(readCtx)
		if rerr != nil {
			if errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, context.Canceled) {
				break // 窗口到期：返回已取到的（可能为空）
			}
			return nil, types.E(types.ErrGeneric, rerr.Error())
		}
		consumed = append(consumed, m)
		out.Messages = append(out.Messages, types.Msg{
			Key:       m.Key,
			Value:     m.Value,
			Partition: int32(m.Partition),
			Offset:    m.Offset,
			Timestamp: m.Time,
		})
		lastOffset = m.Offset
	}
	// 组消费：提交已返回的 offset（at-least-once；一次性语义下的唯一合理选择）
	if cfg.GroupID != "" && len(consumed) > 0 {
		commitCtx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.CommitMessages(commitCtx, consumed...)
		ccancel()
	}
	out.NextOffset = nextCursor(req.Offset, lastOffset, len(out.Messages))
	return out, nil
}

// Publish 发布单条消息。
func (i *impl) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(req.Topic)
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	leader, err := c.dialer.DialLeader(ctx, "tcp", c.brokers[0], topic, c.partition)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error())
	}
	defer leader.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = leader.SetWriteDeadline(dl)
	}
	msg := kafka.Message{
		Key:   []byte(req.Key),
		Value: req.Value,
		Time:  time.Now(),
	}
	// WriteCompressedMessagesAt 返回真实 (partition, offset)，信封据此可对账
	_, partition, offset, _, werr := leader.WriteCompressedMessagesAt(kafka.Gzip.Codec(), msg)
	if werr != nil {
		return nil, types.E(types.ErrGeneric, werr.Error())
	}
	return &types.PublishResult{Partition: partition, Offset: offset}, nil
}

// Close 释放 instance 配置（无长连接）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.conns, instanceID)
	return nil
}

// topicWith 应用 topic_prefix（instance config；02 §4 示例）。
func (c *conn) topicWith(topic string) string {
	if topic == "" {
		return ""
	}
	if c.topicPrefix == "" || strings.HasPrefix(topic, c.topicPrefix) {
		return topic
	}
	return c.topicPrefix + topic
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, err := json.Marshal(manifestJSON())
		if err != nil {
			fmt.Fprintln(os.Stderr, "manifest marshal:", err)
			os.Exit(1)
		}
		fmt.Println(string(b))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conns: map[string]*conn{}}})
}

// manifestJSON 是 manifest 的唯一来源。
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
					"topic":        { "type": "string", "description": "topic（应用 instance 的 topic_prefix）" },
					"max_messages": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 10 },
					"wait":         { "type": "string", "description": "消费等待窗（能力语义时限，ADR-009；宿主 --wait）" }
				},
				"additionalProperties": false
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"required": ["topic", "value"],
				"properties": {
					"topic": { "type": "string" },
					"key":   { "type": "string" },
					"value": { "type": "string", "description": "消息体（UTF-8，≤1MB，宿主按上限校验）" }
				},
				"additionalProperties": false
			}`),
		},
	}
}
