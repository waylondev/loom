package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/waylondev/loom/sdk/types"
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

// TestPublishRequiresConnection 未 Connect 的 instance → UNKNOWN_INSTANCE。
//
// 同时是"插件内没有授权闸门"的反向证据：Publish 只会因为**路由**失败，
// 不会因为"宿主没放行"失败——能否写由 Kafka ACL 决定（ADR-027）。
func TestPublishRequiresConnection(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Invoke(context.Background(), "demo", "mq.publish", map[string]any{
		"topic": "events.new",
		"value": "x",
	})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("code=%v (want UNKNOWN_INSTANCE)", err)
	}
}

// TestUnknownInstance 未 Connect → UNKNOWN_INSTANCE（ADR-010 路由）。
func TestUnknownInstance(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	_, err := i.Invoke(context.Background(), "nope", "mq.consume", map[string]any{
		"topic": "t",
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

// ---- ADR-035：消费位置由入参决定，插件不替调用方选路线 ----

// TestReaderConfigPosition 位置来源的优先级：入参 group > instance 组；
// 显式 offset > 驱动默认最早。offset=0 必须与"未指定"可区分（这就是指针的意义）。
func TestReaderConfigPosition(t *testing.T) {
	zero := int64(0)
	n42 := int64(42)
	grouped := &conn{brokers: []string{"b:9092"}, group: "inst-default", partition: 3, partitionSet: true}
	plain := &conn{brokers: []string{"b:9092"}, partition: 3, partitionSet: true}
	// 未配置 partition：语义上不是"钉死 0 号分区"（ADR-069）
	unset := &conn{brokers: []string{"b:9092"}}

	cases := []struct {
		name        string
		c           *conn
		groupArg    string
		offset      *int64
		wantGroup   string
		wantStart   int64
		wantPartSet bool // 无组才指定单分区
	}{
		{"无组无offset", plain, "", nil, "", kafka.FirstOffset, true},
		{"无组offset0", plain, "", &zero, "", 0, true},
		{"无组offset42", plain, "", &n42, "", 42, true},
		{"instance组无offset", grouped, "", nil, "inst-default", kafka.FirstOffset, false},
		{"instance组offset42", grouped, "", &n42, "inst-default", 42, false},
		{"入参组覆盖instance", grouped, "cli-group", nil, "cli-group", kafka.FirstOffset, false},
		// 未配置 partition 时不得把 0 当成"显式分区"（多分区 topic 会静默只读 0 号）
		{"未配置分区无组", unset, "", nil, "", kafka.FirstOffset, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := readerConfig(tc.c, "t", tc.groupArg, tc.offset, 2*time.Second)
			if cfg.GroupID != tc.wantGroup {
				t.Errorf("GroupID=%q want %q", cfg.GroupID, tc.wantGroup)
			}
			if cfg.StartOffset != tc.wantStart {
				t.Errorf("StartOffset=%d want %d", cfg.StartOffset, tc.wantStart)
			}
			if tc.wantPartSet && cfg.Partition != tc.c.partition {
				t.Errorf("Partition=%d want %d", cfg.Partition, tc.c.partition)
			}
			if !tc.wantPartSet && cfg.Partition != 0 {
				t.Errorf("组消费不应钉死单分区，Partition=%d", cfg.Partition)
			}
			if cfg.Dialer != tc.c.dialer {
				t.Error("Dialer 必须与探测共用（ADR-034）")
			}
		})
	}
}

// TestNextOffsetCursor 空批回显起点；有消息则为最后一条 +1——调用方据此续读。
func TestNextOffsetCursor(t *testing.T) {
	// 该断言只覆盖"游标怎么算"，不依赖 broker：与 Consume 内的同一表达式。
	cursor := func(reqOffset *int64, last int64, got int) int64 {
		next := int64(-1)
		if reqOffset != nil {
			next = *reqOffset
		}
		if got > 0 {
			next = last + 1
		}
		return next
	}
	n7 := int64(7)
	if got := cursor(nil, 0, 0); got != -1 {
		t.Errorf("未指定起点且空批 → -1，got %d", got)
	}
	if got := cursor(&n7, 0, 0); got != 7 {
		t.Errorf("空批回显起点，got %d", got)
	}
	if got := cursor(&n7, 11, 5); got != 12 {
		t.Errorf("有批 → 最后一条+1，got %d", got)
	}
}

// TestCtxCut 是 ADR-079 的回归点：`describeGroups` 的重试等待旧代码一律给
// TIMEOUT，于是 Ctrl-C 打断 `mq groups` 会被谎报成"超时"；`connErr` 旧代码把
// 驱动返回的 deadline 直接归 5，把"我们等不及了"说成"连不上"。
func TestCtxCut(t *testing.T) {
	live := context.Background()
	if err := ctxCut(live, "describeGroups retry"); err != nil {
		t.Fatalf("ctx 仍活着却报错：%v", err)
	}

	dl, cancelDl := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer cancelDl()
	if got := types.FromError(ctxCut(dl, "describeGroups retry")).Code; got != types.ErrTimeout {
		t.Fatalf("到期 → TIMEOUT，got %s", got)
	}

	cancelled, cancel := context.WithCancel(live)
	cancel()
	if got := types.FromError(ctxCut(cancelled, "describeGroups retry")).Code; got != types.ErrCancelled {
		t.Fatalf("取消 → CANCELLED（旧代码这里是 TIMEOUT），got %s", got)
	}

	// connErr：网络错误里的 ctx 结局优先。
	if got := types.FromError(connErr(fmt.Errorf("read tcp: %w", context.DeadlineExceeded))).Code; got != types.ErrTimeout {
		t.Fatalf("驱动包住 deadline → TIMEOUT，got %s", got)
	}
	if got := types.FromError(connErr(context.Canceled)).Code; got != types.ErrCancelled {
		t.Fatalf("错误链里的 canceled → CANCELLED，got %s", got)
	}
}

// TestParentCtxErrIsNotEmptyBatch 两种"到点"必须分开（ADR-078）：
// `--wait` 窗口用完的插件侧表现是 readCtx 到期、父 ctx 仍然活着 → 空批是事实（nil）；
// 宿主 `--timeout`/信号到了 → 批没取完，必须给 6/1，绝不能返回成功。
func TestParentCtxErrIsNotEmptyBatch(t *testing.T) {
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	if err := parentCtxErr(live); err != nil {
		t.Fatalf("父 ctx 未到期却报错：%v", err)
	}

	dl, cancelDl := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDl()
	err := parentCtxErr(dl)
	if err == nil || types.FromError(err).Code != types.ErrTimeout {
		t.Fatalf("宿主 deadline → TIMEOUT，got %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = parentCtxErr(cancelled)
	if err == nil || types.FromError(err).Code != types.ErrCancelled {
		t.Fatalf("信号取消 → CANCELLED，got %v", err)
	}
}

// TestManifestContract manifest 自述契约（能力名归属 + 入参 schema 自述）。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "mq" || m.Driver != "kafka" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	for _, c := range m.Capabilities {
		if !strings.HasPrefix(c, "mq.") {
			t.Errorf("capability %q must be mq.*", c)
		}
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("%q missing config_schemas (ADR-016)", c)
		}
		if _, ok := m.OutputSchemas[c]; !ok {
			t.Errorf("%q missing output_schemas (ADR-041)", c)
		}
	}
}

// ---- ADR-034：SASL/TLS 由插件构造 ----
//
// buildDialer 是纯函数（不拨号），因此能在无 broker 的环境里验证安全层构造：
// 机制解析、凭据校验、TLS 模式。这是"公网托管 Kafka 能不能连"的最小证据。

func TestBuildDialerPlaintext(t *testing.T) {
	d, err := buildDialer(types.ConnConfig{Params: map[string]string{}})
	if err != nil {
		t.Fatalf("plaintext should not fail: %v", err)
	}
	if d.SASLMechanism != nil || d.TLS != nil {
		t.Fatalf("plaintext must set no SASL/TLS: sasl=%v tls=%v", d.SASLMechanism, d.TLS)
	}
}

func TestBuildDialerSASL(t *testing.T) {
	cases := []struct {
		mech string
		want string // Mechanism.Name() 前缀
	}{
		{"plain", "PLAIN"},
		{"PLAIN", "PLAIN"}, // 大小写不敏感
		{"scram-sha-256", "SCRAM-SHA-256"},
		{"scram-sha-512", "SCRAM-SHA-512"},
	}
	for _, c := range cases {
		t.Run(c.mech, func(t *testing.T) {
			d, err := buildDialer(types.ConnConfig{Params: map[string]string{
				"sasl_mechanism": c.mech,
				"sasl_user":      "u",
				"sasl_password":  "p",
			}})
			if err != nil {
				t.Fatalf("buildDialer(%s): %v", c.mech, err)
			}
			if d.SASLMechanism == nil {
				t.Fatal("SASLMechanism is nil")
			}
			if got := d.SASLMechanism.Name(); got != c.want {
				t.Errorf("mechanism = %q, want %q", got, c.want)
			}
		})
	}
}

func TestBuildDialerSASLMissingCredential(t *testing.T) {
	_, err := buildDialer(types.ConnConfig{Params: map[string]string{
		"sasl_mechanism": "plain",
		"sasl_user":      "u", // 缺 password
	}})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrCredentialNotFound {
		t.Fatalf("code=%v (want CREDENTIAL_NOT_FOUND)", err)
	}
}

func TestBuildDialerInvalidMechanism(t *testing.T) {
	_, err := buildDialer(types.ConnConfig{Params: map[string]string{
		"sasl_mechanism": "gssapi",
		"sasl_user":      "u",
		"sasl_password":  "p",
	}})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("code=%v (want BAD_ARGUMENT)", err)
	}
}

func TestBuildDialerTLS(t *testing.T) {
	d, err := buildDialer(types.ConnConfig{Params: map[string]string{"tls": "true"}})
	if err != nil {
		t.Fatalf("tls=true: %v", err)
	}
	if d.TLS == nil || d.TLS.InsecureSkipVerify {
		t.Fatalf("tls=true must verify: cfg=%+v", d.TLS)
	}

	d, err = buildDialer(types.ConnConfig{Params: map[string]string{"tls": "skip-verify"}})
	if err != nil {
		t.Fatalf("tls=skip-verify: %v", err)
	}
	if d.TLS == nil || !d.TLS.InsecureSkipVerify {
		t.Fatalf("skip-verify must set InsecureSkipVerify: cfg=%+v", d.TLS)
	}

	if _, err = buildDialer(types.ConnConfig{Params: map[string]string{"tls": "yes"}}); err == nil {
		t.Fatal("invalid tls mode must fail")
	}
}

// TestBuildDialerSASLSSL 组合：托管 Kafka 的标准形态（SASL_SSL）。
func TestBuildDialerSASLSSL(t *testing.T) {
	d, err := buildDialer(types.ConnConfig{Params: map[string]string{
		"tls":            "true",
		"sasl_mechanism": "scram-sha-512",
		"sasl_user":      "u",
		"sasl_password":  "p",
	}})
	if err != nil {
		t.Fatalf("SASL_SSL: %v", err)
	}
	if d.TLS == nil || d.SASLMechanism == nil {
		t.Fatalf("SASL_SSL needs both: tls=%v sasl=%v", d.TLS, d.SASLMechanism)
	}
}

// TestOffsetSpan 分区可读条数：last 是下一次写入位置（不含），故条数 = last-first；空分区（last<=first）为 0。
func TestOffsetSpan(t *testing.T) {
	cases := []struct {
		first, last, want int64
	}{
		{0, 1, 1},  // 恰好一条（写在 offset 0）
		{0, 5, 5},  // 五条
		{7, 8, 1},  // 单条
		{0, 0, 0},  // 空分区：log start == log end
		{5, 4, 0},  // 保留策略挤掉后 start > end
		{0, -1, 0}, // 从未写入
	}
	for _, c := range cases {
		if got := offsetSpan(c.first, c.last); got != c.want {
			t.Fatalf("offsetSpan(%d,%d)=%d want %d", c.first, c.last, got, c.want)
		}
	}
}

// 出参必须能被 gob 编上 wire：任何结构体（time.Time / kafka.Broker）都会让 RPC
// 编码端失败，宿主只看到 "reading body unexpected EOF"（09 §8.29 的真实事故）。
// 这三条盯的就是"映射层把结构体换成了 JSON 友好值"。
func TestMessageOutIsWireSafe(t *testing.T) {
	m := kafka.Message{
		Key:   []byte("k"),
		Value: []byte("hello-kafka"),
		Time:  time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC),
	}
	out := messageOut(m)
	if out["value"] != "aGVsbG8ta2Fma2E=" {
		t.Fatalf("value=%v want base64(hello-kafka)", out["value"])
	}
	ts, ok := out["timestamp"].(string)
	if !ok || ts != "2026-11-30T08:00:00Z" {
		t.Fatalf("timestamp=%v (%T) 必须是 RFC3339 字符串", out["timestamp"], out["timestamp"])
	}
	if _, ok := out["offset"].(int64); !ok {
		t.Fatalf("offset 类型=%T（schema 声明 integer）", out["offset"])
	}
	assertWireSafe(t, out)
}

func TestPartitionOutUsesBrokerID(t *testing.T) {
	p := kafka.Partition{ID: 0, Leader: kafka.Broker{ID: 1}, Replicas: []kafka.Broker{{ID: 1}}}
	out := partitionOut(p)
	if out["leader"] != 1 {
		t.Fatalf("leader=%v (%T) 必须是 broker ID 而不是 kafka.Broker", out["leader"], out["leader"])
	}
	if out["replicas"] != 1 {
		t.Fatalf("replicas=%v want 1", out["replicas"])
	}
	assertWireSafe(t, out)
}

// assertWireSafe 用 json 编码近似"上得上 wire"：只要值里还有结构体/时间对象，
// 这里就会显形（json 会把 time.Time 悄悄写成字符串，所以 timestamp 另有显式断言）。
func assertWireSafe(t *testing.T, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			switch e.(type) {
			case string, int, int32, int64, float64, bool, nil:
			case []any, map[string]any:
			default:
				t.Fatalf("字段 %s 类型 %T 不是 JSON 友好值", k, e)
			}
		}
	default:
		t.Fatalf("结果必须是 map[string]any，收到 %T", v)
	}
}

// TestPickPartitionStable 同一个 key 必须稳定落到同一分区（Kafka 同 key 有序的前提）。
func TestPickPartitionStable(t *testing.T) {
	ids := []int{0, 1, 2}
	for _, key := range []string{"order-1", "order-2", "user-42", ""} {
		first := pickPartition([]byte(key), ids)
		for n := 0; n < 20; n++ {
			if got := pickPartition([]byte(key), ids); got != first {
				t.Fatalf("key %q 分区漂移：%d vs %d", key, got, first)
			}
		}
	}
}

// TestPickPartitionSpread 有 key 的消息必须真的分散到多个分区；
// 全落 0 号正是 ADR-069 修掉的缺陷（分区选择被硬编码成 instance 的 partition）。
func TestPickPartitionSpread(t *testing.T) {
	ids := []int{0, 1, 2}
	seen := map[int]bool{}
	for i := 0; i < 200; i++ {
		seen[pickPartition([]byte("k"+string(rune('a'+i%26))+string(rune('0'+i%10))), ids)] = true
	}
	if len(seen) < 2 {
		t.Fatalf("keyed 消息没有分散到多个分区：%v", seen)
	}
}

// TestPickPartitionInRange 选出的分区必须来自给定集合（含单分区 topic）。
func TestPickPartitionInRange(t *testing.T) {
	for _, ids := range [][]int{{0}, {0, 3}, {2, 5, 7}} {
		allowed := map[int]bool{}
		for _, id := range ids {
			allowed[id] = true
		}
		for i := 0; i < 50; i++ {
			if got := pickPartition([]byte("key-"+string(rune('a'+i%26))), ids); !allowed[got] {
				t.Fatalf("分区 %d 不在集合 %v 内", got, ids)
			}
		}
	}
}
