package cli

import (
	"testing"

	"github.com/waylondev/loom/internal/envelope"
)

// ADR-090：插件在 result.warnings 里说的运行期告警，由宿主提升进信封 warnings。
// 这是插件唯一能把「结果不完整」告诉 agent 的带外通道——留在 result 里等于没说。

func TestLiftResultWarnings(t *testing.T) {
	env := envelope.OK("http.get", "hb", "http:raw", map[string]any{
		"status":   200,
		"body":     "{}",
		"warnings": []any{"响应体被截断：共 5000 字节，只返回前 100 字节"},
	}, 0)
	liftResultWarnings(env)
	if len(env.Warnings) != 1 {
		t.Fatalf("warnings 未提升: %v", env.Warnings)
	}
	if _, ok := env.Result.(map[string]any)["warnings"]; ok {
		t.Fatalf("提升后 result 里不应再有 warnings")
	}
}

func TestLiftResultWarningsShapes(t *testing.T) {
	cases := []struct {
		name     string
		result   map[string]any
		wantWarn int
		keep     bool // result 里是否保留 warnings
	}{
		{"字符串数组", map[string]any{"warnings": []string{"a", "b"}}, 2, false},
		{"空数组", map[string]any{"warnings": []string{}}, 0, false},
		{"非字符串元素", map[string]any{"warnings": []any{1, 2}}, 0, true},
		{"不是数组", map[string]any{"warnings": "oops"}, 0, true},
		{"没有该键", map[string]any{"status": 200}, 0, false},
	}
	for _, c := range cases {
		env := envelope.OK("http.get", "hb", "http:raw", c.result, 0)
		liftResultWarnings(env)
		if len(env.Warnings) != c.wantWarn {
			t.Fatalf("%s: warnings=%v", c.name, env.Warnings)
		}
		_, present := env.Result.(map[string]any)["warnings"]
		if present != c.keep {
			t.Fatalf("%s: result.warnings 保留=%v want %v", c.name, present, c.keep)
		}
	}
}
