package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/registry"
)

// seedManifestCache 造一份磁盘 manifest 缓存，让 ReadManifestCached 命中缓存、
// 不启动任何插件进程（测试只关心"命令面从哪来"，不关心握手）。
func seedManifestCache(t *testing.T, home, pluginDir, name, kind, driver string, caps []string) {
	t.Helper()
	bin := filepath.Join(pluginDir, name)
	if err := os.WriteFile(bin, []byte("fake-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	m := registry.Manifest{
		Kind:         kind,
		Driver:       driver,
		Version:      "0.1.0",
		SDKVersion:   "0.3.0",
		Capabilities: caps,
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"path":     bin,
		"size":     st.Size(),
		"mtime_ns": st.ModTime().UnixNano(),
		"manifest": json.RawMessage(raw),
	})
	if err != nil {
		t.Fatal(err)
	}
	p := registry.ManifestCachePath(home, bin)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCatalogAddsInstalledPlugins（ADR-105）：插件装在目录里、config 里没有它的实例，
// 能力和命令面也必须存在——否则 agent 从 schema 看到能力、调用却得到
// `unknown command "<kind>"`。
func TestCatalogAddsInstalledPlugins(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedManifestCache(t, home, pluginDir, "loom-plugin-cache-memory.exe", "cache", "memory",
		[]string{"cache.get", "cache.set"})
	seedManifestCache(t, home, pluginDir, "loom-plugin-mq-nats.exe", "mq", "nats",
		[]string{"mq.publish"})

	// config 里一个 cache/mq 实例都没有。
	cfg := &config.File{Version: 1, Instances: []config.Instance{
		{ID: "e", Plugin: "echo:echo"},
	}}
	e := env{home: home, pluginDir: pluginDir, cfgPath: filepath.Join(home, "config.yaml")}
	cat := buildCatalog(cfg, e)

	for _, want := range []string{"cache", "mq"} {
		if !seenKindOf(cat, want) {
			t.Errorf("kind %q 未被补进命令目录（插件已安装但无实例）", want)
		}
	}
	if cat.specs["cache"]["cache.get"] == nil || cat.specs["cache"]["cache.set"] == nil {
		t.Fatalf("cache.get/cache.set 不在 specs 里: %v", cat.specs["cache"])
	}
	if cat.specs["mq"]["mq.publish"] == nil {
		t.Fatalf("mq.publish 不在 specs 里: %v", cat.specs["mq"])
	}

	// 命令树里必须真的出现 kind 子命令。
	names := map[string]bool{}
	for _, c := range cat.dynamicKindCmds() {
		names[c.Name()] = true
	}
	if !names["cache"] || !names["mq"] {
		t.Fatalf("动态命令树缺少 kind 命令: %v", names)
	}

	// 实例归属仍只来自 config：没有 cache 实例，就不该凭空出现实例。
	if len(cat.capInstances["cache.get"]) != 0 {
		t.Fatalf("capInstances 不应出现实例: %v", cat.capInstances["cache.get"])
	}
}
