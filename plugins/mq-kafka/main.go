// Command loom-plugin-mq-kafka 是 Kafka 消息插件（M3 第一方驱动）。
//
// 能力：mq.consume / mq.publish / mq.partitions / mq.offsets。
//
// 调用语义（一次性有界）：
//   - consume 在 `--wait` 窗口内最多取 MaxMessages 条后**返回一个信封**，不做长驻流；
//     窗口内无消息 → 返回空列表（合法结果，不是错误）；
//   - publish 返回 partition + offset；
//   - partitions 列出 topic 的分区与 leader；
//   - offsets 回传每个分区的首末 offset（用于判断"还有多少没读"，不含读取动作）。
//
// 权限由 Kafka ACL（按 topic/group 授权）决定，插件与宿主都不做二次授权判定。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/segmentio/kafka-go/sasl/scram"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "mq"
	driver     = "kafka"
	version    = "0.4.5"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）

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

// conn 是单 instance 的集群描述（Kafka 无长连接语义：Reader/Conn 按调用建立）。
type conn struct {
	brokers     []string
	group       string
	topicPrefix string
	partition   int
	// partitionSet 区分"显式配置了分区"与"没配置（值为 0 的默认零值）"。
	// 不区分会把"没配"当成"钉死 0 号分区"：publish 全落一个分区、
	// consume 在多分区 topic 上静默只读 0 号（ADR-069）。
	partitionSet bool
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
	partSet := false
	if v := cfg.Params["partition"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return types.E(types.ErrBadArgument, "partition 必须是非负整数")
		}
		part = n
		partSet = true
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
		return fail(types.ErrConnectFailed, err)
	}
	_ = c.Close()

	i.mu.Lock()
	defer i.mu.Unlock()
	i.conns[instanceID] = &conn{
		brokers:      brokers,
		group:        cfg.Params["group"],
		topicPrefix:  cfg.Params["topic_prefix"],
		partition:    part,
		partitionSet: partSet,
		dialer:       d,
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
	if group == "" && c.partitionSet {
		cfg.Partition = c.partition // 无组 + 显式分区 = 单分区直读
	}
	return cfg
}

// pickPartition 用库自带的分区器（Murmur2 = Java 客户端默认分区器）在给定
// 分区集合上选一个。抽成函数只为能在不起 broker 的情况下钉死"同 key 同分区"
// 这条排序契约；哈希算法本身不在插件里实现（ADR-069）。
func pickPartition(key []byte, ids []int) int {
	return kafka.Murmur2Balancer{}.Balance(kafka.Message{Key: key}, ids...)
}

// nextCursor 计算回给调用方的不透明游标：有消息取最后一条 +1，// 空批回显请求起点，起点未指定则 -1（无明确位置）。宿主不解释这个值。
func nextCursor(reqOffset *int64, lastOffset int64, got int) int64 {
	if got > 0 {
		return lastOffset + 1
	}
	if reqOffset != nil {
		return *reqOffset
	}
	return -1
}

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
//
// instanceID 是路由键（哪个实例）；params 键名与 manifest 入参 schema 一致
// （topic / group / offset / max_messages / wait / key / value）。
// 能力未实现 → SERVICE_NOT_AVAILABLE。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "mq.consume":
		return i.consume(ctx, instanceID, params)
	case "mq.publish":
		return i.publish(ctx, instanceID, params)
	case "mq.partitions":
		return i.partitions(ctx, instanceID, params)
	case "mq.offsets":
		return i.offsets(ctx, instanceID, params)
	case "mq.groups":
		return i.groups(ctx, instanceID, params)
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

// int64Param 取 int64 参数（缺省返回 0）。
func int64Param(params map[string]any, key string) int64 {
	switch t := params[key].(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	default:
		return 0
	}
}

// consume 在 wait 窗口内最多取 max_messages 条（ADR-009 一次性有界）。
func (i *impl) consume(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(strParam(params, "topic"))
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

	// 位置由入参决定：group（入参优先于 instance 默认组）/ offset（显式绝对值）。
	group := strParam(params, "group")
	var offset *int64
	if _, ok := params["offset"]; ok {
		o := int64Param(params, "offset")
		offset = &o
	}

	// 组消费前先要一次组状态：kafka-go 的组 Reader 把 JoinGroup 的
	// GROUP_AUTHORIZATION_FAILED 吞在后台重试里，对外只表现为"窗口内没有消息"，
	// 授权拒绝会被伪装成空批（合法结果）。组状态请求会立刻把授权错误抛出来。
	if effGroup := group; effGroup != "" || c.group != "" {
		if effGroup == "" {
			effGroup = c.group
		}
		if gerr := c.probeGroupAccess(ctx, effGroup); gerr != nil {
			return nil, gerr
		}
	}

	// 无组且未显式配置分区时，kafka-go 的非组 Reader 只能读**一个**分区
	// （ReaderConfig.Partition 的零值是 0），多分区 topic 会静默只读 0 号、
	// 其余分区一字节都读不到。单分区 topic 没有歧义，直接读；多分区则要求
	// 调用方明确路线（组 = 覆盖全部分区；或 instance 配置 partition）。
	cc := c
	if group == "" && !c.partitionSet {
		parts, perr := c.readPartitions(ctx, topic)
		if perr != nil {
			return nil, perr
		}
		if len(parts) != 1 {
			return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
				"topic %s 有 %d 个分区，无组消费只能读单分区：给 --group（组位置，覆盖全部分区）或在 instance 配置 partition",
				topic, len(parts)))
		}
		one := *c
		one.partition, one.partitionSet = parts[0].ID, true
		cc = &one
	}

	cfg := readerConfig(cc, topic, group, offset, wait)
	r := kafka.NewReader(cfg)
	defer r.Close()
	// 无组的单分区直读：kafka-go 的 ReaderConfig.StartOffset **只对消费组生效**，
	// 不显式 SetOffset 的话 `--offset` 会被静默忽略、每批都从分区最早一条重读
	// （CI 翻页验收首跑就是这么红的：offset=2 读回的仍是 0、1）。
	// 组消费不在这里设：位置归 broker 上的组位置，入参 offset 只是 fallback。
	if cfg.GroupID == "" && offset != nil {
		if serr := r.SetOffset(*offset); serr != nil {
			return nil, fail(types.ErrGeneric, serr)
		}
	}

	readCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	// next 是回给调用方的不透明游标：本批最后一条 +1；空批回显起点，未指定则 -1。
	var lastOffset int64
	messages := []any{}
	consumed := []kafka.Message{}
	for len(messages) < max {
		m, rerr := r.ReadMessage(readCtx)
		if rerr != nil {
			if errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, context.Canceled) {
				// 两种"到点"必须分开：`--wait` 窗口用完 → 空批是**事实**；
				// 宿主 `--timeout`/信号到了 → 这一批**没取完**，报成功等于告诉 agent
				// "窗口里没有更多消息"，而它其实连窗口都没等满（ADR-078）。
				if perr := parentCtxErr(ctx); perr != nil {
					return nil, perr
				}
				break
			}
			return nil, fail(types.ErrGeneric, rerr)
		}
		consumed = append(consumed, m)
		messages = append(messages, messageOut(m))

		lastOffset = m.Offset
	}
	// 组消费：提交已返回的 offset（at-least-once；一次性语义下的唯一合理选择）
	if cfg.GroupID != "" && len(consumed) > 0 {
		commitCtx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.CommitMessages(commitCtx, consumed...)
		ccancel()
	}
	next := nextCursor(offset, lastOffset, len(messages))
	return map[string]any{"messages": messages, "next_offset": next}, nil
}

// parentCtxErr 区分两种"到点"：`--wait` 窗口用完（空批是事实，返回 nil 让调用方正常收尾）
// 与宿主 `--timeout`/信号到了（这一批没取完，不能报成功——ADR-078）。判定看**父 ctx**，
// 不看 readCtx：readCtx = WithTimeout(parent, wait)，它自己的到期才是"窗口用完"。
// 判定本身来自共享面（ADR-079）；文案留在现场。
func parentCtxErr(ctx context.Context) error {
	switch types.CtxCode(ctx) {
	case types.ErrTimeout:
		return types.E(types.ErrTimeout, "consume window cut short by --timeout: batch incomplete")
	case types.ErrCancelled:
		return types.E(types.ErrCancelled, "consume cancelled by signal: batch incomplete")
	}
	return nil
}

// ctxCut 是"我方时钟/信号到了、这件事没做完"的统一出口（ADR-079）：
// 到期 → 6，取消 → 1。ctx 仍活着时返回 nil，调用方继续自己的等待。
func ctxCut(ctx context.Context, what string) error {
	switch types.CtxCode(ctx) {
	case types.ErrTimeout:
		return types.E(types.ErrTimeout, what+": --timeout reached before it finished")
	case types.ErrCancelled:
		return types.E(types.ErrCancelled, what+": cancelled by signal before it finished")
	}
	return nil
}

// connErr 是网络错误的统一出口：先问 ctx 结局（ADR-077 的同类现场——驱动返回的
// `context.DeadlineExceeded` 也满足 net.Error，直接归 5 就把"我们等不及了"说成
// "连不上"；Canceled 则会被说成连接失败），其余才归 CONNECT_FAILED。
func connErr(err error) error {
	if code := types.CtxCodeOf(err); code != "" {
		return types.E(code, err.Error())
	}
	return fail(types.ErrConnectFailed, err)
}

// publish 发布单条消息。
func (i *impl) publish(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(strParam(params, "topic"))
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	value := strParam(params, "value")
	if value == "" {
		return nil, types.E(types.ErrBadArgument, "value 必须提供")
	}
	// encoding=base64 时先解码再发（与 mq.consume 的 encoding 自述对称，可直接回喂）。
	if strParam(params, "encoding") == "base64" {
		raw, derr := base64.StdEncoding.DecodeString(value)
		if derr != nil {
			return nil, types.E(types.ErrBadArgument, "encoding=base64 但 value 不是合法 base64："+derr.Error())
		}
		value = string(raw)
	}
	key := strParam(params, "key")
	msg := kafka.Message{
		Value: []byte(value),
		Time:  time.Now(),
	}
	// 没给 key 时 Key 必须是 nil，不能是空切片：Kafka 分区器把 nil 当"无 key"
	// （随机/粘性），把空切片当"有 key 且为空"（固定哈希到同一分区）——
	// 后者会让所有无 key 消息挤在一个分区里（ADR-069）。
	if key != "" {
		msg.Key = []byte(key)
	}
	// 分区选择：显式配置了 partition 就定点写；否则交给库的分区器
	// （Murmur2 = Java 客户端默认分区器，同一个 key 稳定落同一分区——
	// 这是 Kafka "同 key 有序"的前提，不能在插件里自研哈希，ADR-069）。
	leaderPart := c.partition
	if !c.partitionSet {
		parts, perr := c.readPartitionsRaw(ctx, topic)
		// 新 topic：Kafka 客户端的正常行为是"发一条让 broker 按
		// auto.create.topics.enable 建"，而不是要求调用方先开 topic。实测 broker 在
		// metadata 请求时就会建（一次失败的 publish 之后 topic 已在），所以这里给一个
		// 短窗口重读，而不是让调用方的第一条消息必然失败。
		for i := 0; i < 3 && errors.Is(perr, kafka.UnknownTopicOrPartition); i++ {
			time.Sleep(150 * time.Millisecond)
			parts, perr = c.readPartitionsRaw(ctx, topic)
		}
		if perr != nil {
			return nil, fail(types.ErrGeneric, perr)
		}
		if len(parts) == 0 {
			return nil, types.E(types.ErrGeneric, "topic 无分区: "+topic)
		}
		ids := make([]int, 0, len(parts))
		for _, p := range parts {
			ids = append(ids, p.ID)
		}
		leaderPart = pickPartition(msg.Key, ids)
	}
	leader, err := c.dialer.DialLeader(ctx, "tcp", c.brokers[0], topic, leaderPart)
	if err != nil {
		return nil, fail(types.ErrConnectFailed, err)
	}
	defer leader.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = leader.SetWriteDeadline(dl)
	}
	// WriteCompressedMessagesAt 返回真实 (partition, offset)，信封据此可对账
	_, partition, offset, _, werr := leader.WriteCompressedMessagesAt(kafka.Gzip.Codec(), msg)
	if werr != nil {
		return nil, fail(types.ErrGeneric, werr)
	}
	return map[string]any{"partition": partition, "offset": offset}, nil
}

// partitions 列出 topic 的分区与 leader（只读元数据，不消费）。
func (i *impl) partitions(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(strParam(params, "topic"))
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	parts, derr := c.readPartitions(ctx, topic)
	if derr != nil {
		return nil, derr
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		out = append(out, partitionOut(p))

	}
	return map[string]any{"partitions": out, "count": len(out)}, nil
}

// offsets 回传每个分区的首/末 offset 与可读条数（不含读取动作）。
//
// 这是"先看剩多少、再决定读多少"的只读原语：位置由调用方决定，插件不缓存游标。
func (i *impl) offsets(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	topic := c.topicWith(strParam(params, "topic"))
	if topic == "" {
		return nil, types.E(types.ErrBadArgument, "topic 必须提供")
	}
	parts, derr := c.readPartitions(ctx, topic)
	if derr != nil {
		return nil, derr
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		lc, lerr := c.dialer.DialLeader(ctx, "tcp", c.brokers[0], topic, p.ID)
		if lerr != nil {
			return nil, fail(types.ErrConnectFailed, lerr)
		}
		first, ferr := lc.ReadFirstOffset()
		last, xerr := lc.ReadLastOffset()
		_ = lc.Close()
		if ferr != nil {
			return nil, fail(types.ErrGeneric, ferr)
		}
		if xerr != nil {
			return nil, fail(types.ErrGeneric, xerr)
		}
		out = append(out, map[string]any{
			"partition": p.ID,
			"first":     first,
			"last":      last,
			"available": offsetSpan(first, last),
		})
	}
	return map[string]any{"offsets": out, "count": len(out)}, nil
}

// groups 只读查询消费组（组协议属 Kafka 知识 → 插件；请求构造与解析由 kafka-go 的
// Client/DescribeGroups/OffsetFetch 完成，插件不碰 wire 格式）。
//
// 两种用法收敛成**同一份出参**（I1：同能力字段集恒定）：
//   - 不给 group：`groups` 填组清单，`group`/`state`/`members`/`offsets` 为空。
//   - 给了 group：`groups` 为空，其余按该组填（状态、成员分配、逐分区 committed/last/lag）。
//
// lag = 分区末 offset − 已提交 offset；从未提交（committed = -1）时 lag 为 null，
// 因为此时组会按 auto.offset.reset 从最早或最晚开始——报 0 或报全额都是假数。
func (i *impl) groups(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	addr := kafka.TCP(c.brokers...)
	cl := kafka.Client{Addr: addr, Transport: c.transport()}

	out := map[string]any{
		"groups":       []any{},
		"count":        0,
		"group":        "",
		"state":        "",
		"members":      []any{},
		"member_count": 0,
		"offsets":      []any{},
		"total_lag":    int64(0),
	}

	group := strParam(params, "group")
	if group == "" {
		resp, lerr := cl.ListGroups(ctx, &kafka.ListGroupsRequest{Addr: addr})
		if lerr != nil {
			return nil, fail(types.ErrConnectFailed, lerr)
		}
		if resp.Error != nil {
			return nil, fail(types.ErrGeneric, resp.Error)
		}
		list := make([]any, 0, len(resp.Groups))
		for _, g := range resp.Groups {
			list = append(list, map[string]any{
				"group":         g.GroupID,
				"protocol_type": g.ProtocolType,
				"coordinator":   int(g.Coordinator),
			})
		}
		out["groups"] = list
		out["count"] = len(list)
		return out, nil
	}

	// ---- 组详情：状态 + 成员分配 ----
	// 组相关的两个请求必须落到协调者，不能落到"集群里随便一个 broker"（见 coordAddr）。
	dresp, derr := describeGroups(ctx, &cl, addr, group)
	if derr != nil {
		return nil, derr
	}
	if len(dresp.Groups) == 0 {
		return nil, types.E(types.ErrGeneric, "group 不存在: "+group)
	}
	g := dresp.Groups[0]
	if g.Error != nil {
		return nil, fail(types.ErrGeneric, g.Error)
	}
	members := make([]any, 0, len(g.Members))
	for _, m := range g.Members {
		assigns := make([]any, 0, len(m.MemberAssignments.Topics))
		for _, t := range m.MemberAssignments.Topics {
			parts := make([]any, 0, len(t.Partitions))
			for _, p := range t.Partitions {
				parts = append(parts, int(p))
			}
			assigns = append(assigns, map[string]any{"topic": t.Topic, "partitions": parts})
		}
		members = append(members, map[string]any{
			"member_id":   m.MemberID,
			"client_id":   m.ClientID,
			"client_host": m.ClientHost,
			"assignments": assigns,
		})
	}
	out["group"] = g.GroupID
	out["state"] = g.GroupState
	out["members"] = members
	out["member_count"] = len(members)

	// ---- 已提交位置 + 分区末位置 → lag ----
	caddr, cerr := coordAddr(ctx, &cl, addr, group)
	if cerr != nil {
		return nil, cerr
	}
	oresp, oerr := cl.OffsetFetch(ctx, &kafka.OffsetFetchRequest{Addr: caddr, GroupID: group})
	if oerr != nil {
		return nil, fail(types.ErrConnectFailed, oerr)
	}
	if oresp.Error != nil {
		return nil, fail(types.ErrGeneric, oresp.Error)
	}
	topicFilter := c.topicWith(strParam(params, "topic"))
	rows := []any{}
	var total int64
	// 行集合以 **topic 的真实分区** 为准，不以 OffsetFetch 返回的为准：
	// 从未提交过的分区不会出现在 OffsetFetch 里，若按它出行，"没提交"就会被
	// 静默表示成"没有这一行"，agent 看到的是"这个组没积压"而不是"不知道"
	// （ADR-070）。真实分区清单保证了 committed=-1 / lag=null 这一行一定在。
	topics := make([]string, 0, len(oresp.Topics))
	for topic := range oresp.Topics {
		if topicFilter == "" || topic == topicFilter {
			topics = append(topics, topic)
		}
	}
	if topicFilter != "" && len(topics) == 0 {
		// 组在该 topic 上一个分区都没提交过：仍然如实出行（全部 null）。
		topics = append(topics, topicFilter)
	}
	sort.Strings(topics)
	for _, topic := range topics {
		committed := map[int]int64{}
		for _, p := range oresp.Topics[topic] {
			if p.Error != nil {
				return nil, fail(types.ErrGeneric, p.Error)
			}
			committed[int(p.Partition)] = p.CommittedOffset
		}
		parts, perr := c.readPartitions(ctx, topic)
		if perr != nil {
			return nil, perr
		}
		for _, p := range parts {
			cur, ok := committed[int(p.ID)]
			if !ok {
				cur = -1 // 未提交：位置未知
			}
			last, lerr := c.lastOffset(ctx, topic, int(p.ID))
			if lerr != nil {
				return nil, lerr
			}
			row := map[string]any{
				"topic":     topic,
				"partition": int(p.ID),
				"committed": cur,
				"last":      last,
				"lag":       nil,
			}
			if cur >= 0 {
				lag := last - cur
				if lag < 0 {
					lag = 0 // 提交位点被保留策略挤到末位置之后
				}
				row["lag"] = lag
				total += lag
			}
			rows = append(rows, row)
		}
	}
	// 稳定排序：OffsetFetch 的 Topics 是 map，Go 遍历序随机，出参必须确定（03 §顺序与确定性）
	sort.SliceStable(rows, func(a, b int) bool {
		ra, rb := rows[a].(map[string]any), rows[b].(map[string]any)
		ta, tb := ra["topic"].(string), rb["topic"].(string)
		if ta != tb {
			return ta < tb
		}
		return ra["partition"].(int) < rb["partition"].(int)
	})
	out["offsets"] = rows
	out["count"] = len(rows)
	out["total_lag"] = total
	return out, nil
}

// hostPort 是一个"只知道 host:port"的 net.Addr：FindCoordinator 返回的是主机名 + 端口，
// 直接拼 net.TCPAddr 需要先解析 IP，而解析不是我们的职责（交给拨号时的 net.Dial）。
type hostPort struct {
	host string
	port int
}

func (h hostPort) Network() string { return "tcp" }
func (h hostPort) String() string  { return net.JoinHostPort(h.host, strconv.Itoa(h.port)) }

// describeGroups 查组详情，落点由 coordAddr 解析出的协调者决定。
//
// 为什么要重试：组**从未提交过**（broker 还没为它加载协调者）时，第一轮
// DescribeGroups 会返回 NOT_COORDINATOR(16)，下一次同样的请求就正常了。这是
// Kafka 的协调者加载时序，不是失败——真机上"刚 publish 完立刻查组"稳定复现。
// 最多 3 轮（300ms 间隔，重试前重新 FindCoordinator），仍失败才把最后一轮的结果交出去，
// 不无限重试、不把错误吞掉（ADR-009 一次性语义）。
func describeGroups(ctx context.Context, cl *kafka.Client, addr net.Addr, group string) (*kafka.DescribeGroupsResponse, error) {
	var last *kafka.DescribeGroupsResponse
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				// 旧代码这里一律给 TIMEOUT：Ctrl-C 打断 `mq groups` 会被谎报成"超时"。
				return nil, ctxCut(ctx, "describeGroups retry cut short")
			case <-time.After(300 * time.Millisecond):
			}
		}
		caddr, err := coordAddr(ctx, cl, addr, group)
		if err != nil {
			return nil, err
		}
		resp, derr := cl.DescribeGroups(ctx, &kafka.DescribeGroupsRequest{Addr: caddr, GroupIDs: []string{group}})
		if derr != nil {
			return nil, connErr(derr)
		}
		last = resp
		if len(resp.Groups) == 0 || !errors.Is(resp.Groups[0].Error, kafka.NotCoordinatorForGroup) {
			return resp, nil
		}
	}
	return last, nil
}

// coordAddr 解析消费组的协调者地址。
//
// 为什么必须问一次：kafka-go 的 Client.OffsetFetch / DescribeGroups 只把请求发到
// 调用方给的地址（roundTrip 不做协调者发现），所以把"集群里第一个 broker"当协调者
// 在单节点上侥幸能过，在多 broker 上会稳定收到 NOT_COORDINATOR(16)。
// 由 broker 自己的 FindCoordinator 给出答案，插件不猜分区到节点的映射。
func coordAddr(ctx context.Context, cl *kafka.Client, addr net.Addr, group string) (net.Addr, error) {
	resp, err := cl.FindCoordinator(ctx, &kafka.FindCoordinatorRequest{
		Addr:    addr,
		Key:     group,
		KeyType: kafka.CoordinatorKeyTypeConsumer,
	})
	if err != nil {
		return nil, connErr(err)
	}
	if resp.Error != nil {
		return nil, fail(types.ErrGeneric, resp.Error)
	}
	if resp.Coordinator == nil {
		return nil, types.E(types.ErrGeneric, "FindCoordinator 未返回协调者: "+group)
	}
	return hostPort{host: resp.Coordinator.Host, port: resp.Coordinator.Port}, nil
}

// lastOffset 取分区末 offset（下一次写入的位置）。
func (c *conn) lastOffset(ctx context.Context, topic string, partition int) (int64, error) {
	lc, err := c.dialer.DialLeader(ctx, "tcp", c.brokers[0], topic, partition)
	if err != nil {
		return 0, fail(types.ErrConnectFailed, err)
	}
	defer lc.Close()
	last, xerr := lc.ReadLastOffset()
	if xerr != nil {
		return 0, fail(types.ErrGeneric, xerr)
	}
	return last, nil
}

// probeGroupAccess 向组协调者要一次组状态，用它的错误把"没权限"与"没消息"分开。
// 非组 Reader 之前的这一步是唯一的额外往返：没有它，JoinGroup 的授权拒绝
// 会被 kafka-go 在后台重试到窗口结束（ADR-070）。
func (c *conn) probeGroupAccess(ctx context.Context, group string) error {
	addr := kafka.TCP(c.brokers...)
	cl := kafka.Client{Addr: addr, Transport: c.transport()}
	// describeGroups/coordAddr 返回的已经是分类好的 PluginError（15 在那里就归了
	// CONNECT_FAILED），这里不能再包一层——包了会把 5 降回 GENERIC，并把
	// "CONNECT_FAILED: " 前缀塞进 message（真机已实测到这个双重包装）。
	resp, err := describeGroups(ctx, &cl, addr, group)
	if err != nil {
		return err
	}
	if len(resp.Groups) > 0 && resp.Groups[0].Error != nil {
		return fail(types.ErrGeneric, resp.Groups[0].Error)
	}
	return nil
}

// transport 把实例的安全层（TLS/SASL）搬给 kafka.Client（管理类 API 用；Reader/Writer
// 走 Dialer）。Dialer.DialFunc 只负责 TCP，TLS 与 SASL 由 Transport 在同一层完成，
// 与 Reader 路径共用同一份证书/凭据事实（ADR-034）。
func (c *conn) transport() *kafka.Transport {
	return &kafka.Transport{
		Dial:     c.dialer.DialFunc,
		TLS:      c.dialer.TLS,
		SASL:     c.dialer.SASLMechanism,
		ClientID: "loom",
	}
}

// authzErr 判断是否是 broker 的**授权**拒绝（不是认证失败，也不是连不上）。
//
// kafka-go 把 Kafka 错误码实现成 kafka.Error 哨兵值，errors.Is 能精确命中——
// 不做字符串匹配，也不自己维护错误码表（ADR-066：分类在插件，词汇在 SDK）。
func authzErr(err error) bool {
	switch {
	case errors.Is(err, kafka.TopicAuthorizationFailed),
		errors.Is(err, kafka.GroupAuthorizationFailed),
		errors.Is(err, kafka.ClusterAuthorizationFailed),
		errors.Is(err, kafka.TransactionalIDAuthorizationFailed),
		errors.Is(err, kafka.BrokerAuthorizationFailed),
		errors.Is(err, kafka.DelegationTokenAuthorizationFailed):
		return true
	}
	return false
}

// retriableErr 判断是否是 broker「暂时没就绪」的错误——重试有意义，不是调用方写错了。
//
// 为什么不用 `kafka.Error.Temporary()`：协议把 retriable 定得很宽，连
// `UnknownTopicOrPartition`(3)、`InvalidMessage`(1) 都在里面。那些是"你要的东西不存在 /
// 请求语义不对"，重试不会变好；按 CONNECT_FAILED 报 exit 5 会把"参数/语义错"伪装成
// "服务抖动"。因此这里只收**拓扑与协调器尚未就绪**这一类，集合就在本函数里，不扩散成
// 通用分类器（ADR-075）。
func retriableErr(err error) bool {
	var e kafka.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e {
	case kafka.GroupCoordinatorNotAvailable, // 15：新建/重启 broker 首次组请求（__consumer_offsets 未就绪）
		kafka.NotCoordinatorForGroup,       // 16：协调器搬了家
		kafka.GroupLoadInProgress,          // 14：组正在 rebalance
		kafka.LeaderNotAvailable,           // 5：分区还没选出 leader
		kafka.NotLeaderForPartition,        // 6：leader 换了
		kafka.PreferredLeaderNotAvailable,  // 80：首选 leader 未回归
		kafka.NotController,                // 41：controller 换了
		kafka.NotEnoughReplicas,            // 19：ISR 不足
		kafka.NotEnoughReplicasAfterAppend: // 20：写入后 ISR 仍不足
		return true
	}
	return false
}

// fail 把驱动错误映射成信封错误：授权拒绝 → AUTHORIZATION_FAILED(7)，
// broker 暂时没就绪 → CONNECT_FAILED(5)，其余按调用点给的默认码。
// message 始终是驱动原文（I4）——分类只决定 exit_code，不改写一个字。
func fail(def types.ErrorCode, err error) error {
	// 错误只处理一次：已分类的 PluginError 原样上行。否则一次双重包装就会让
	// 5 变回 1，并把 "CONNECT_FAILED: " 前缀塞进 message（I4 保真）。
	var pe *types.PluginError
	if errors.As(err, &pe) {
		return err
	}
	switch {
	case authzErr(err):
		return types.E(types.ErrAuthorizationFailed, err.Error())
	case retriableErr(err):
		return types.E(types.ErrConnectFailed, err.Error())
	}
	return types.E(def, err.Error())
}

// offsetSpan 是分区可读条数。ReadFirstOffset/ReadLastOffset 取的是 log start / log end
// offset，**end 是下一次写入位置（不含）**，所以条数就是 last-first；把 end 当成
// "最后一条的下标" 再加 1 会凭空多出一条（空分区 0/0 变 1，5 条变 6，已由真实 broker 证实）。
func offsetSpan(first, last int64) int64 {
	if last <= first {
		return 0
	}
	return last - first
}

// readPartitionsRaw 只做"连上 + 读 metadata"，错误保持原样（kafka.Error）。
// readPartitions 会把错误包成 PluginError，那层包装不带 Unwrap，errors.Is
// 就此中断——需要区分 UnknownTopicOrPartition 这类具体码的调用方用这个。
func (c *conn) readPartitionsRaw(ctx context.Context, topic string) ([]kafka.Partition, error) {
	cl, err := c.dialer.DialContext(ctx, "tcp", c.brokers[0])
	if err != nil {
		return nil, connErr(err)
	}
	defer cl.Close()
	return cl.ReadPartitions(topic)
}

// readPartitions 读 topic 的分区元数据（一次连接）。
func (c *conn) readPartitions(ctx context.Context, topic string) ([]kafka.Partition, error) {
	parts, perr := c.readPartitionsRaw(ctx, topic)
	if perr != nil {
		// Kafka 的 "[3] Unknown Topic Or Partition" 是术语，agent 读不出"是 topic
		// 还没建还是 broker 坏了"。这里换成人话，其余仍走 fail 的分类。
		if errors.Is(perr, kafka.UnknownTopicOrPartition) {
			// 人话在前（agent 要能判断"该先 publish 建出来"），原文在后（排障与
			// 验收脚本按 Kafka 术语 grep，ADR-094）。丢掉原文等于把上游的证词删了。
			return nil, types.E(types.ErrGeneric, fmt.Sprintf(
				"topic 不存在（broker 上还没有这个 topic）: %s（Kafka: %v）", topic, perr))
		}
		return nil, fail(types.ErrGeneric, perr)
	}
	if len(parts) == 0 {
		return nil, types.E(types.ErrGeneric, "topic 无分区: "+topic)
	}
	return parts, nil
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
			"mq.consume", "mq.publish", "mq.partitions", "mq.offsets", "mq.groups",
		},
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"mq.publish"},
		ConfigSchemas: map[string]json.RawMessage{
			"mq.consume": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic":        { "type": "string", "description": "topic（应用 instance 的 topic_prefix）" },
					"group":        { "type": "string", "description": "消费组（给了就按 broker 组位置续读，覆盖全部分区）" },
					"offset":       { "type": "integer", "minimum": 0, "description": "显式起点（省略=由驱动/组位置决定；用返回的 next_offset 续读）" },
					"max_messages": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 10 },
					"wait":         { "type": "string", "description": "消费等待窗（能力语义时限，ADR-009；如 5s/100ms）" }
				},
				"additionalProperties": false
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"required": ["topic", "value"],
				"properties": {
					"topic": { "type": "string" },
					"key":   { "type": "string", "description": "分区键（省略=随机分区；给了就按 Murmur2 稳定落同一分区）" },
					"value": { "type": "string", "description": "消息体（UTF-8 原文，≤1MB，宿主按上限校验）；encoding=base64 时按 base64 解码后再发" },
					"encoding": { "type": "string", "enum": ["utf8", "base64"], "default": "utf8", "description": "value 的编码：utf8=文本原文（缺省），base64=字节的 base64（可直接回喂 mq.consume 的 value）" }
				},
				"additionalProperties": false
			}`),
			"mq.partitions": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic": { "type": "string", "description": "topic（应用 instance 的 topic_prefix）" }
				},
				"additionalProperties": false
			}`),
			"mq.offsets": json.RawMessage(`{
				"type": "object",
				"required": ["topic"],
				"properties": {
					"topic": { "type": "string", "description": "topic（应用 instance 的 topic_prefix）" }
				},
				"additionalProperties": false
			}`),
			"mq.groups": json.RawMessage(`{
				"type": "object",
				"properties": {
					"group": { "type": "string", "description": "消费组名；省略则列出全部组" },
					"topic": { "type": "string", "description": "只看该 topic 的位点与 lag（省略=组内全部 topic）" }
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
							"key":       { "type": "string" },
							"value":     { "type": "string", "description": "base64 编码的消息体" },
							"encoding":  { "type": "string", "description": "恒为 base64：value 是按字节原样返回的 base64；与 http 的 encoding 同名字义（ADR-099）" },
							"partition": { "type": "integer" },
							"offset":    { "type": "integer" },
							"timestamp": { "type": "string" }
						}
					} },
					"next_offset": { "type": "integer", "description": "续读游标（-1=无明确位置）" }
				},
				"required": ["messages", "next_offset"]
			}`),
			"mq.publish": json.RawMessage(`{
				"type": "object",
				"properties": {
					"partition": { "type": "integer" },
					"offset":    { "type": "integer" }
				},
				"required": ["partition", "offset"]
			}`),
			"mq.partitions": json.RawMessage(`{
				"type": "object",
				"properties": {
					"partitions": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"partition": { "type": "integer" },
							"leader":    { "type": "integer" },
							"replicas":  { "type": "integer" }
						}
					} },
					"count": { "type": "integer" }
				},
				"required": ["partitions", "count"]
			}`),
			"mq.offsets": json.RawMessage(`{
				"type": "object",
				"properties": {
					"offsets": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"partition": { "type": "integer" },
							"first":     { "type": "integer" },
							"last":      { "type": "integer" },
							"available": { "type": "integer", "description": "可读条数（last-first；末 offset 是下一次写入位置，不含）" }
						}
					} },
					"count": { "type": "integer" }
				},
				"required": ["offsets", "count"]
			}`),
			"mq.groups": json.RawMessage(`{
				"type": "object",
				"properties": {
					"groups": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"group":         { "type": "string" },
							"protocol_type": { "type": "string", "description": "组协议（consumer 等）" },
							"coordinator":   { "type": "integer", "description": "协调者 broker id" }
						}
					} },
					"count":        { "type": "integer", "description": "列表条数；给了 group 时为 offsets 条数" },
					"group":        { "type": "string" },
					"state":        { "type": "string", "description": "组状态（Stable/Empty/PreparingRebalance 等）" },
					"member_count": { "type": "integer" },
					"members": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"member_id":   { "type": "string" },
							"client_id":   { "type": "string" },
							"client_host": { "type": "string" },
							"assignments": { "type": "array", "items": {
								"type": "object",
								"properties": {
									"topic":      { "type": "string" },
									"partitions": { "type": "array", "items": { "type": "integer" } }
								}
							} }
						}
					} },
					"offsets": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"topic":     { "type": "string" },
							"partition": { "type": "integer" },
							"committed": { "type": "integer", "description": "已提交 offset（-1=从未提交）" },
							"last":      { "type": "integer", "description": "分区末 offset（下一次写入位置）" },
							"lag":       { "type": ["integer", "null"], "description": "last-committed；未提交为 null（不知道组会从哪开始）" }
						}
					} },
					"total_lag": { "type": "integer" }
				},
				"required": ["groups", "count", "group", "state", "member_count", "members", "offsets", "total_lag"]
			}`),
		},
	}
}

// messageOut 把一条消息映射为 JSON 友好值（04 §4.2 / sdk/types.Canonical 的边界）。
//
// 关键：`timestamp` 必须是**字符串**。kafka-go 给的 `m.Time` 是 time.Time 结构体，
// 直接塞进 map[string]any 会在 gob 编码端失败（`gob: type not registered for interface: time.Time`），
// 宿主只看到 "reading body unexpected EOF"。SDK 明确不翻译结构体，映射责任在插件这一层。
func messageOut(m kafka.Message) map[string]any {
	ts := ""
	if !m.Time.IsZero() {
		ts = m.Time.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"key":       string(m.Key),
		"value":     base64.StdEncoding.EncodeToString(m.Value),
		"encoding":  "base64",
		"partition": int32(m.Partition),
		"offset":    m.Offset,
		"timestamp": ts,
	}
}

// partitionOut 把分区元数据映射为 JSON 友好值：`leader` 取 broker **ID**。
//
// kafka.Partition.Leader 是 kafka.Broker 结构体（同样上不了 wire，症状同上），
// 而 schema 里 leader 声明为 integer。
func partitionOut(p kafka.Partition) map[string]any {
	return map[string]any{
		"partition": p.ID,
		"leader":    p.Leader.ID,
		"replicas":  len(p.Replicas),
	}
}
