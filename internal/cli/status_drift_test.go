package cli

import (
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/registry"
)

// TestManifestDrift 覆盖"登记元数据 ↔ manifest 自述"的对账（ADR-053）。
// 只对 probes 里有的 ref 比较：没 spawn 过的插件不产生偏差，也不假装覆盖。
func TestManifestDrift(t *testing.T) {
	idx := &registry.Index{Plugins: map[string]registry.IndexEntry{
		"db:file":   {Kind: "db", Driver: "file", Version: "0.1.0", SDKVersion: "0.2.0"},
		"mq:kafka":  {Kind: "mq", Driver: "kafka", Version: "0.1.0", SDKVersion: "0.2.0"},
		"echo:echo": {Kind: "echo", Driver: "echo", Version: "0.1.0", SDKVersion: "0.2.0"},
	}}

	t.Run("一致", func(t *testing.T) {
		probes := map[string]*registry.Manifest{
			"db:file":  {Kind: "db", Driver: "file", Version: "0.1.0", SDKVersion: "0.2.0"},
			"mq:kafka": {Kind: "mq", Driver: "kafka", Version: "0.1.0", SDKVersion: "0.2.0"},
		}
		if d := manifestDrift(idx, probes); len(d) != 0 {
			t.Errorf("应无偏差，实际 %v", d)
		}
	})

	t.Run("未探测的插件不参与", func(t *testing.T) {
		// echo:echo 在 idx 里但不在 probes（未被实例引用）→ 不比对、不报
		if d := manifestDrift(idx, map[string]*registry.Manifest{}); len(d) != 0 {
			t.Errorf("未 spawn 的插件不该产生偏差，实际 %v", d)
		}
	})

	t.Run("版本漂移", func(t *testing.T) {
		probes := map[string]*registry.Manifest{
			"db:file":  {Kind: "db", Driver: "file", Version: "0.2.0", SDKVersion: "0.2.0"},
			"mq:kafka": {Kind: "mq", Driver: "kafka", Version: "0.1.0", SDKVersion: "0.2.0"},
		}
		d := manifestDrift(idx, probes)
		if len(d) != 1 {
			t.Fatalf("应恰有 1 条，实际 %v", d)
		}
		if !strings.Contains(d[0], "db:file index=0.1.0/0.2.0 manifest=0.2.0/0.2.0") {
			t.Errorf("差异描述应两侧都给出，实际 %q", d[0])
		}
	})

	t.Run("sdk 漂移", func(t *testing.T) {
		probes := map[string]*registry.Manifest{
			"mq:kafka": {Kind: "mq", Driver: "kafka", Version: "0.1.0", SDKVersion: "0.3.0"},
		}
		d := manifestDrift(idx, probes)
		if len(d) != 1 || !strings.Contains(d[0], "manifest=0.1.0/0.3.0") {
			t.Errorf("实际 %v", d)
		}
	})

	t.Run("多条按 ref 排序", func(t *testing.T) {
		probes := map[string]*registry.Manifest{
			"mq:kafka":  {Kind: "mq", Driver: "kafka", Version: "9.9.9", SDKVersion: "0.2.0"},
			"db:file":   {Kind: "db", Driver: "file", Version: "9.9.9", SDKVersion: "0.2.0"},
			"echo:echo": {Kind: "echo", Driver: "echo", Version: "9.9.9", SDKVersion: "0.2.0"},
		}
		d := manifestDrift(idx, probes)
		if len(d) != 3 {
			t.Fatalf("应 3 条，实际 %v", d)
		}
		if !strings.HasPrefix(d[0], "db:file ") || !strings.HasPrefix(d[2], "mq:kafka ") {
			t.Errorf("顺序应为 ref 字典序，实际 %v", d)
		}
	})
}
