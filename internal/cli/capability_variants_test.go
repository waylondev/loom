package cli

import (
	"encoding/json"
	"testing"

	"github.com/waylondev/loom/internal/registry"
)

// 同能力被多个插件声明（实测来源：mq-kafka 的 publish 出参无 retain，
// mq-mqtt 多一个 retain 且 required）。这些测试钉住三条规则：
//   - 命令面 flag = 并集（不让任一插件的能力从 CLI 消失，也不随 config 顺序漂移）；
//   - 运行期校验用**实例所属插件**的声明（否则健康调用会产出假 warnings）；
//   - 自省视图顶层描述确定性 primary（字典序最小），`plugins` 给逐插件精确声明。
func kafkaPublishManifest() *registry.Manifest {
	return &registry.Manifest{
		Kind: "mq", Driver: "kafka", Version: "0.2.1", SDKVersion: "0.2.0",
		Capabilities: []string{"mq.publish"},
		ConfigSchemas: map[string]json.RawMessage{
			"mq.publish": json.RawMessage(`{"type":"object","required":["topic"],"properties":{"topic":{"type":"string"},"value":{"type":"string"}}}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"mq.publish": json.RawMessage(`{"type":"object","required":["partition","offset"],"properties":{"partition":{"type":"integer"},"offset":{"type":"integer"}}}`),
		},
		WriteCapabilities: []string{"mq.publish"},
	}
}

func mqttPublishManifest() *registry.Manifest {
	return &registry.Manifest{
		Kind: "mq", Driver: "mqtt", Version: "0.2.0", SDKVersion: "0.2.0",
		Capabilities: []string{"mq.publish"},
		ConfigSchemas: map[string]json.RawMessage{
			"mq.publish": json.RawMessage(`{"type":"object","required":["topic"],"properties":{"topic":{"type":"string"},"value":{"type":"string"},"retain":{"type":"boolean"}}}`),
		},
		OutputSchemas: map[string]json.RawMessage{
			"mq.publish": json.RawMessage(`{"type":"object","required":["partition","offset","retain"],"properties":{"partition":{"type":"integer"},"offset":{"type":"integer"},"retain":{"type":"boolean"}}}`),
		},
		WriteCapabilities: []string{"mq.publish"},
	}
}

func buildVariantCatalog(t *testing.T) *catalog {
	t.Helper()
	c := &catalog{specs: map[string]map[string]*capabilitySpec{}, capInstances: map[string][]map[string]any{}}
	c.addCap("mq", "mq.publish", "mq:kafka", kafkaPublishManifest())
	c.addCap("mq", "mq.publish", "mq:mqtt", mqttPublishManifest())
	return c
}

func TestCatalogVariantsPropsAreUnionAndPrimaryDeterministic(t *testing.T) {
	c := buildVariantCatalog(t)
	spec := c.specs["mq"]["mq.publish"]
	if len(spec.siblings) != 2 {
		t.Fatalf("siblings=%d, want 2", len(spec.siblings))
	}
	// flag 并集：retain（mqtt 声明）+ topic/value（两者都声明）
	for _, key := range []string{"topic", "value", "retain"} {
		if _, ok := spec.props[key]; !ok {
			t.Fatalf("props 缺 %q：命令面必须是各插件声明的并集", key)
		}
	}
	// primary = 字典序最小插件引用（与 config 书写顺序无关）
	if spec.plugin != "mq:kafka" {
		t.Fatalf("primary=%q, want mq:kafka", spec.plugin)
	}

	// 反向书写顺序不能改变 primary（03 §5.2 自合成结构必须确定）
	rev := &catalog{specs: map[string]map[string]*capabilitySpec{}, capInstances: map[string][]map[string]any{}}
	rev.addCap("mq", "mq.publish", "mq:mqtt", mqttPublishManifest())
	rev.addCap("mq", "mq.publish", "mq:kafka", kafkaPublishManifest())
	if got := rev.specs["mq"]["mq.publish"].plugin; got != "mq:kafka" {
		t.Fatalf("逆序 primary=%q, want mq:kafka（primary 不能随书写顺序漂移）", got)
	}
}

func TestCapSpecForInstanceUsesOwnSchema(t *testing.T) {
	c := buildVariantCatalog(t)
	spec := c.specs["mq"]["mq.publish"]

	// kafka 实例：出参只要求 partition/offset，用 mqtt 的 schema 校验会报"缺 retain"
	eff := spec.forInstance("mq-kafka") // 配置里两种写法都要认
	if eff.plugin != "mq:kafka" {
		t.Fatalf("forInstance(mq-kafka) → %q", eff.plugin)
	}
	var out map[string]any
	if err := json.Unmarshal(eff.output, &out); err != nil {
		t.Fatal(err)
	}
	var req []any
	req, _ = out["required"].([]any)
	for _, r := range req {
		if r == "retain" {
			t.Fatalf("kafka 的出参 schema 不应要求 retain（来自 mqtt 的声明）")
		}
	}

	// 未知插件 → 回退聚合 spec，不 panic、不静默返回 nil
	if got := spec.forInstance("mq:nope"); got == nil {
		t.Fatal("未知插件必须回退到聚合 spec")
	}
	// 无兄弟声明（内建兜底）→ 自身
	if got := (&capabilitySpec{capability: "file.list"}).forInstance("file:sftp"); got == nil {
		t.Fatal("无 siblings 时必须返回自身")
	}
}

func TestServiceSchemaExposesPerPluginVariants(t *testing.T) {
	c := buildVariantCatalog(t)
	insts := []map[string]any{
		{"id": "kafka", "plugin": "mq-kafka"},
		{"id": "mqtt", "plugin": "mq-mqtt"},
	}
	sch := serviceSchema("mq.publish", insts, c.specs["mq"]["mq.publish"])

	if sch["plugin"] != "mq:kafka" {
		t.Fatalf("顶层 plugin=%v, want mq:kafka", sch["plugin"])
	}
	variants, ok := sch["plugins"].([]map[string]any)
	if !ok || len(variants) != 2 {
		t.Fatalf("plugins 变体=%v, want 2 项", sch["plugins"])
	}
	if variants[0]["plugin"] != "mq:kafka" || variants[1]["plugin"] != "mq:mqtt" {
		t.Fatalf("变体顺序必须按 plugin 引用字典序：%v", variants)
	}
	// 每项携带自己的 required/output，调用方可据此选实例
	out, _ := variants[1]["output"].(map[string]any)
	if out == nil {
		t.Fatalf("mqtt 变体缺 output")
	}
	if out["required"] == nil {
		t.Fatalf("mqtt 变体缺 required")
	}
	// 变体必须是**各自插件自己的**声明，不能被聚合/primary 覆盖：
	// kafka 没有 retain，mqtt 有（这正是运行期错用 schema 产出假 warnings 的根因）。
	kafkaProps, _ := variants[0]["properties"].(map[string]any)
	mqttProps, _ := variants[1]["properties"].(map[string]any)
	if _, ok := kafkaProps["retain"]; ok {
		t.Fatalf("kafka 变体不应含 retain（被 mqtt 的声明污染）")
	}
	if _, ok := mqttProps["retain"]; !ok {
		t.Fatalf("mqtt 变体应含 retain")
	}
}
