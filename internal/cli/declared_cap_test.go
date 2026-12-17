package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/registry"
)

// declInstance 造一个"实例级声明了能力、插件二进制还没装"的 config 片段。
func declInstance(caps map[string]config.CapabilityDecl) *config.File {
	return &config.File{Version: 1, Instances: []config.Instance{{
		ID:           "pets",
		Plugin:       "http:raw",
		Capabilities: caps,
	}}}
}

func objInput(props ...string) map[string]any {
	properties := map[string]any{}
	for _, p := range props {
		properties[p] = map[string]any{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": properties}
}

// TestCatalogRegistersDeclaredCapabilities（ADR-125）：实例级声明必须在**插件未安装**时
// 就长到命令树上——否则"声明说能做、命令说没有"，agent 只会认为能力不存在。
func TestCatalogRegistersDeclaredCapabilities(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := declInstance(map[string]config.CapabilityDecl{
		"http.list_pets": {Input: objInput("limit"), Output: map[string]any{"type": "object"}},
		"http.create_pet": {
			Input: objInput("body"),
			Write: true,
		},
	})
	e := env{home: home, pluginDir: pluginDir, cfgPath: filepath.Join(home, "config.yaml")}
	cat := buildCatalog(cfg, e)

	for _, cap := range []string{"http.list_pets", "http.create_pet"} {
		if cat.specs["http"][cap] == nil {
			t.Fatalf("%s 未登记进 specs: %v", cap, cat.specs["http"])
		}
	}
	// 命令名 = 能力名去 kind 后的 kebab 形态。
	got := map[string]bool{}
	for _, c := range cat.dynamicKindCmds() {
		if c.Name() != "http" {
			continue
		}
		for _, sub := range c.Commands() {
			got[sub.Name()] = true
		}
	}
	if !got["list-pets"] || !got["create-pet"] {
		t.Fatalf("命令树缺 list-pets/create-pet: %v", got)
	}
	// 写分类来自声明，不靠名字猜。
	if !cat.specs["http"]["http.create_pet"].writeKnown ||
		!cat.specs["http"]["http.create_pet"].write {
		t.Fatalf("write: true 未生效: %+v", cat.specs["http"]["http.create_pet"])
	}
	// 实例归属记上了。
	if len(cat.capInstances["http.list_pets"]) != 1 {
		t.Fatalf("capInstances 应记 1 个实例: %v", cat.capInstances["http.list_pets"])
	}
}

// TestCatalogDeclaredAndManifestNoDuplicateInstance（ADR-125）：同一条能力既由 manifest
// 声明、又由实例声明时，自省视图不能把同一个实例列两遍。
func TestCatalogDeclaredAndManifestNoDuplicateInstance(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedManifestCache(t, home, pluginDir, "loom-plugin-http-raw.exe", "http", "raw",
		[]string{"http.get", "http.send"})

	cfg := &config.File{Version: 1, Instances: []config.Instance{{
		ID:     "pets",
		Plugin: "http:raw",
		Capabilities: map[string]config.CapabilityDecl{
			"http.get":       {Input: objInput("path")},
			"http.list_pets": {Input: objInput("limit")},
		},
	}}}
	e := env{home: home, pluginDir: pluginDir, cfgPath: filepath.Join(home, "config.yaml")}
	cat := buildCatalog(cfg, e)

	if n := len(cat.capInstances["http.get"]); n != 1 {
		t.Fatalf("同一实例被登记 %d 次（manifest + 实例声明应合并成 1 次）: %v", n, cat.capInstances["http.get"])
	}
	if cat.specs["http"]["http.get"] == nil || cat.specs["http"]["http.list_pets"] == nil {
		t.Fatalf("两类声明都应进 specs: %v", cat.specs["http"])
	}
}

// TestSessionBindAcceptsDeclaredCapability（ADR-125）：bind 的能力二分必须承认
// 实例级声明，否则调用会在绑定期被判成 SERVICE_NOT_AVAILABLE。
func TestSessionBindAcceptsDeclaredCapability(t *testing.T) {
	s := &session{
		capability: "http.list_pets",
		instance:   "pets",
		manifest: &registry.Manifest{
			Capabilities: []string{"http.get", "http.send"},
		},
		inst: &config.Instance{
			ID:     "pets",
			Plugin: "http:raw",
			Capabilities: map[string]config.CapabilityDecl{
				"http.list_pets": {Input: objInput("limit")},
			},
		},
	}
	if !s.declaresCapability() {
		t.Fatalf("实例声明应被识别")
	}

	// 未声明（manifest 与实例都没有）仍然要被拒。
	s.capability = "http.nope"
	if s.declaresCapability() {
		t.Fatalf("未声明的能力不应被放过")
	}
}

// 字符集一致性不在这里做跨包断言：registry 的 `validCapability` 允许叶子含 `.`，
// 但"恰好一个点"的规则会让 `a.b.c` 失效，结果与 config 侧 `[a-z0-9_-]` 判定一致；
// 两处各写一份是为了依赖方向（config 在 registry 下层），由 config 包内的
// TestCapabilityDeclLeafCharset 盯住可接受/不可接受的边界。
