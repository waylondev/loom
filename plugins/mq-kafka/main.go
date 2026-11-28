// Command loom-plugin-mq-kafka 是 Kafka 消息插件（M3 第一方驱动）。
//
// 能力：mq.consume / mq.publish（manifest 不声明 guard.sql_param：MQ 无 SQL 文法）。
//
// 调用语义（ADR-009：一次性有界）：
//   - consume 在 `--wait` 窗口内最多取 MaxMessages 条后**返回一个信封**，不做长驻流；
//     窗口内无消息 → 返回空列表（合法结果，不是错误）；
//   - publish 只在宿主策略放行（WriteAllowed=true）时执行，返回 partition + offset。
//
// 连接级只读（05 §1.5）：Kafka 的 consumer 天然只读；producer 仅在 WriteAllowed
// 为 true 时才被构造——插件不持有可写 producer 时，写路径物理不可达。
package main

import (
	"context"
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
)

const (
	kind       = "mq"
	driver     = "kafka"
	version    = "0.1.0"
	sdkVersion = "0.1.0"

	// 资源上限（05 §3.6；宿主 guard 亦独立钳位，这里是第二道）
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
	Guard         guardDecl                  `json:"guard"`
}

type guardDecl struct {
	SQLParam string `json:"sql_param"`
	Dialect  string `json:"dialect,omitempty"`
}

// conn 是单 instance 的集群描述（Kafka 无长连接语义：Reader/Conn 按调用建立）。
type conn struct {
	brokers      []string
	group        string
	topicPrefix  string
	partition    int
	writeAllowed bool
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
			"mq-kafka: brokers 必须配置（instance config brokers，逗号分隔或 YAML 列表）")
	}
	part := 0
	if v := cfg.Params["partition"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return types.E(types.ErrBadArgument, "mq-kafka: partition 必须是非负整数")
		}
		part = n
	}
	// 可达性探测：与第一个 broker 建连（失败 → CONNECT_FAILED，E 结尾的码由宿主映射 exit 5）
	d := &kafka.Dialer{Timeout: cfg.Timeout}
	c, err := d.DialContext(ctx, "tcp", brokers[0])
	if err != nil {
		return types.E(types.ErrConnectFailed, "mq-kafka: dial "+brokers[0]+" 失败: "+err.Error())
	}
	_ = c.Close()

	i.mu.Lock()
	defer i.mu.Unlock()
	i.conns[instanceID] = &conn{
		brokers:      brokers,
		group:        cfg.Params["group"],
		topicPrefix:  cfg.Params["topic_prefix"],
		partition:    part,
		writeAllowed: cfg.WriteAllowed,
	}
	return nil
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
		return nil, types.E(types.ErrUnknownInstance, "mq-kafka: no config for instance "+instanceID)
	}
	return c, nil
}

// Consume 在 wait 窗口内最多取 MaxMessages 条（ADR-009 一次性有界）。
func (i *impl) Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(req.Topic)
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "mq-kafka: topic 必须提供")
	}
	max := req.MaxMessages
	if max <= 0 || max > maxMessages {
		max = maxMessages
	}
	wait := req.Wait
	if wait <= 0 {
		wait = 5 * time.Second
	}

	cfg := kafka.ReaderConfig{
		Brokers:     c.brokers,
		GroupID:     c.group,
		Topic:       topic,
		MinBytes:    1,
		MaxBytes:    1 << 20,
		MaxWait:     minDuration(wait, 500*time.Millisecond),
		StartOffset: kafka.FirstOffset,
	}
	// 无 group 时用单分区读（partition 参数），有 group 时交给组协调
	if c.group == "" {
		cfg.GroupID = ""
		cfg.Partition = c.partition
	}
	r := kafka.NewReader(cfg)
	defer r.Close()

	readCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	out := &types.ConsumeResult{Messages: []types.Msg{}}
	consumed := []kafka.Message{}
	for len(out.Messages) < max {
		m, rerr := r.ReadMessage(readCtx)
		if rerr != nil {
			if errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, context.Canceled) {
				break // 窗口到期：返回已取到的（可能为空）
			}
			return nil, types.E(types.ErrGeneric, "mq-kafka: read failed: "+rerr.Error())
		}
		consumed = append(consumed, m)
		out.Messages = append(out.Messages, types.Msg{
			Key:       m.Key,
			Value:     m.Value,
			Partition: int32(m.Partition),
			Offset:    m.Offset,
			Timestamp: m.Time,
		})
	}
	// 组消费：提交已返回的 offset（at-least-once；一次性语义下的唯一合理选择）
	if c.group != "" && len(consumed) > 0 {
		commitCtx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.CommitMessages(commitCtx, consumed...)
		ccancel()
	}
	return out, nil
}

// Publish 发布单条消息（WriteAllowed=false → READONLY_VIOLATION，05 §1.5）。
func (i *impl) Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !c.writeAllowed {
		// 双保险：宿主管策略已拦；插件不持有可写 producer（05 §1.5）
		return nil, types.E(types.ErrReadOnlyViolation,
			"mq-kafka: publish denied (WriteAllowed=false)")
	}
	topic := c.topicWith(req.Topic)
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "mq-kafka: topic 必须提供")
	}
	leader, err := kafka.DialLeader(ctx, "tcp", c.brokers[0], topic, c.partition)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, "mq-kafka: dial leader failed: "+err.Error())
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
		return nil, types.E(types.ErrGeneric, "mq-kafka: publish failed: "+werr.Error())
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
					"value": { "type": "string", "description": "消息体（UTF-8，≤1MB，宿主 guard 钳位）" }
				},
				"additionalProperties": false
			}`),
		},
		// MQ 能力无 SQL 文法 → guard.sql_param 留空（04 §3 条款 5）
		Guard: guardDecl{},
	}
}
