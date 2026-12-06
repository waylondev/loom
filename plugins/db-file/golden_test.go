package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// outputSchema 是 manifest 里一份出参 schema 的最小投影（只取对账要用的两段）。
type outputSchema struct {
	Required   []string                   `json:"required"`
	Properties map[string]json.RawMessage `json:"properties"`
}

func decodeSchema(t *testing.T, raw json.RawMessage) outputSchema {
	t.Helper()
	var s outputSchema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("output_schemas 不是合法 JSON：%v", err)
	}
	return s
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestOutputSchemasMatchInvoke 是插件侧出参 golden 门禁（docs/10 §3.3 / §5 第 2 条）。
//
// 断言的是**双向**一致，而不是单向包含：
//   - 声明的 required 键，真实 result 里必须有（少一个 = 承诺没兑现）；
//   - 真实 result 里出现的每个键，声明里必须有（多一个 = 契约漂移，agent 会漏解析）；
//   - 声明里出现过的键，在至少一个用例里必须真的出现过（多了 = `limit` 那类死参数：
//     宿主与 `loom schema` 如实承诺，插件从不读取）。
//
// 用例只用 SQLite 内存态可构造的调用，因此这个门禁能离线跑，不需要任何外部服务。
func TestOutputSchemasMatchInvoke(t *testing.T) {
	ctx := context.Background()
	m := buildManifest()

	i := &impl{conn: map[string]*engine{}}
	if err := i.Connect(ctx, "g", types.ConnConfig{DSN: filepath.Join(t.TempDir(), "g.db")}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer i.Close(ctx, "g")

	if _, err := invoke(i, ctx, "g", "db.write", map[string]any{
		"sql": "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t (v) VALUES ('a'),('b'),('c')",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cases := []struct {
		capability string
		params     map[string]any
	}{
		{"db.query", map[string]any{"sql": "SELECT id, v FROM t ORDER BY id"}},
		{"db.query", map[string]any{"sql": "SELECT id FROM t ORDER BY id", "max_rows": 2}},
		{"db.query", map[string]any{"sql": "SELECT id FROM t WHERE id < 0"}},
		{"db.write", map[string]any{"sql": "UPDATE t SET v = v WHERE 0"}},
		{"db.schema", map[string]any{}},
	}

	produced := map[string]map[string]bool{}
	for _, c := range cases {
		res, err := invoke(i, ctx, "g", c.capability, c.params)
		if err != nil {
			t.Fatalf("%s(%v): %v", c.capability, c.params, err)
		}
		s, ok := m.OutputSchemas[c.capability]
		if !ok {
			t.Fatalf("%s 没有 output_schemas 声明", c.capability)
		}
		sch := decodeSchema(t, s)

		for _, k := range sch.Required {
			if _, ok := res[k]; !ok {
				t.Errorf("%s %v：required 键 %q 没出现在 result（%v）", c.capability, c.params, k, keysOf(res))
			}
		}
		for k := range res {
			if _, ok := sch.Properties[k]; !ok {
				t.Errorf("%s %v：result 键 %q 未在 output_schemas 声明（声明的有 %v）",
					c.capability, c.params, k, keysOf(rawKeys(sch.Properties)))
			}
		}
		if produced[c.capability] == nil {
			produced[c.capability] = map[string]bool{}
		}
		for k := range res {
			produced[c.capability][k] = true
		}
	}

	for cap, schRaw := range m.OutputSchemas {
		sch := decodeSchema(t, schRaw)
		for k := range sch.Properties {
			if !produced[cap][k] {
				t.Errorf("%s：output_schemas 声明了 %q，但没有任何用例产出过它（死声明）", cap, k)
			}
		}
	}

	// 声明的能力必须都有用例；否则新增能力时门禁会静默放过。
	for _, cap := range m.Capabilities {
		if produced[cap] == nil {
			t.Errorf("能力 %q 没有 golden 用例", cap)
		}
	}
}

func rawKeys(m map[string]json.RawMessage) map[string]any {
	out := make(map[string]any, len(m))
	for k := range m {
		out[k] = nil
	}
	return out
}
