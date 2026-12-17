package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// TestDeclaredCapDuplicatingManifestIsError（ADR-126）：声明不得重复表达插件自己的能力。
//
// 实测过的后果：`operationId: get` 生成的 `http.get` 声明与 manifest 的 http.get 合并成
// 同一能力，flag 归属按变体切分——`loom http get --path /x` 报
// "`--path` 未由插件 http:raw 声明（该参数属于同一能力的兄弟插件）"，
// 内建能力当场失效，而错误读起来像调用方拼错了 flag。
func TestDeclaredCapDuplicatingManifestIsError(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	e := env{home: home, pluginDir: pluginDir, cfgPath: filepath.Join(home, "config.yaml")}
	cfg := declInstance(map[string]config.CapabilityDecl{"http.get": {Input: objInput("id")}})

	// 预置 manifest 缓存（格式见 registry.manifest_cache.go），避免在测试里执行插件进程：
	// 身份是 (规范化绝对路径, size, mtime_ns)，三者必须与磁盘上的文件一致。
	// Windows 的插件发现要求 `.exe` 后缀（internal/registry/reconcile.go 的 platformExtPattern），
	// 少了它这棵树根本没有插件、撞名也就无从发生——测试必须按平台造文件名。
	binName := "loom-plugin-http-raw"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	bin := filepath.Join(pluginDir, binName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	abs, aerr := filepath.Abs(bin)
	if aerr != nil {
		t.Fatal(aerr)
	}
	raw, merr := json.Marshal(&registry.Manifest{
		Kind: "http", Driver: "raw", Version: "9.9.9", SDKVersion: "0.3.0",
		Capabilities: []string{"http.get", "http.send"},
	})
	if merr != nil {
		t.Fatal(merr)
	}
	cachePath := registry.ManifestCachePath(e.home, abs)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload, pr := json.Marshal(map[string]any{
		"path": filepath.Clean(abs), "size": st.Size(), "mtime_ns": st.ModTime().UnixNano(),
		"manifest": json.RawMessage(raw),
	})
	if pr != nil {
		t.Fatal(pr)
	}
	if err := os.WriteFile(cachePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	cat := buildCatalog(cfg, e)
	if cat.err == nil {
		t.Fatal("声明与 manifest 撞名必须记成硬错误（CONFIG_INVALID），否则内建能力会被静默削弱")
	}
	if !strings.Contains(cat.err.Error(), "不得重复表达同一能力") {
		t.Fatalf("错误信息应点名原因，实际 %v", cat.err)
	}
}

// TestCommandNameCollisionIsError（ADR-126）：两个能力名归一成同一条命令必须报错。
//
// `http.list_pets` 与 `http.list-pets` 都合法，但命令名把 `_` 换成 `-` 之后同形；
// cobra 只会留下一个——"少了一条能力但没人知道"。
func TestCommandNameCollisionIsError(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	e := env{home: home, pluginDir: pluginDir, cfgPath: filepath.Join(home, "config.yaml")}
	cfg := declInstance(map[string]config.CapabilityDecl{
		"http.list_pets": {Input: objInput("a")},
		"http.list-pets": {Input: objInput("b")},
	})
	cat := buildCatalog(cfg, e)
	if cat.err == nil {
		t.Fatal("命令名撞车必须报错")
	}
	if !strings.Contains(cat.err.Error(), "归一成同一条命令") {
		t.Fatalf("错误信息应说明归一，实际 %v", cat.err)
	}
}
