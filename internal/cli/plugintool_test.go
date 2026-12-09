package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/registry"
)

// TestValidatePluginYAML 校验 plugin.yaml 自洽检查。
func TestValidatePluginYAML(t *testing.T) {
	cases := []struct {
		name string
		p    pluginYAML
		ok   bool
	}{
		{"valid", pluginYAML{Kind: "db", Driver: "mydb", Version: "0.1.0", SDKVersion: "0.1.0", Capabilities: []string{"db.query"}}, true},
		{"missing kind", pluginYAML{Driver: "mydb", Version: "0.1.0", SDKVersion: "0.1.0", Capabilities: []string{"db.query"}}, false},
		{"bad kind", pluginYAML{Kind: "DB", Driver: "mydb", Version: "0.1.0", SDKVersion: "0.1.0", Capabilities: []string{"db.query"}}, false},
		{"new kind ok", pluginYAML{Kind: "cache", Driver: "memory", Version: "0.1.0", SDKVersion: "0.1.0", Capabilities: []string{"cache.get"}}, true},
		{"bad driver", pluginYAML{Kind: "db", Driver: "Bad Driver!", Version: "0.1.0", SDKVersion: "0.1.0", Capabilities: []string{"db.query"}}, false},
		{"missing version", pluginYAML{Kind: "db", Driver: "mydb", SDKVersion: "0.1.0", Capabilities: []string{"db.query"}}, false},
		{"missing caps", pluginYAML{Kind: "db", Driver: "mydb", Version: "0.1.0", SDKVersion: "0.1.0"}, false},
	}
	for _, c := range cases {
		err := validatePluginYAML(&c.p)
		if c.ok && err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: expected error", c.name)
		}
	}
}

// TestScaffoldPluginGeneratesFiles 验证 init 生成全部骨架文件且内容自洽。
func TestScaffoldPluginGeneratesFiles(t *testing.T) {
	dir := t.TempDir()
	files, err := scaffoldPlugin(dir, "db", "mydb")
	if err != nil {
		t.Fatalf("scaffoldPlugin: %v", err)
	}
	want := map[string]bool{
		"plugin.yaml": false, "go.mod": false, "main.go": false,
		"main_test.go": false, "plugin.example.yaml": false,
	}
	for _, f := range files {
		want[f] = true
	}
	for name, ok := range want {
		if !ok {
			t.Errorf("missing generated file %q", name)
		}
	}

	// main.go 必须含能力数组（trailing comma）与 config_schemas map（trailing comma）
	mainGo, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if !strings.Contains(string(mainGo), `"db.write",`) {
		t.Errorf("main.go 缺 db.write 能力（含 trailing comma）:\n%s", mainGo)
	}
	if !strings.Contains(string(mainGo), "json.RawMessage(`{") {
		t.Errorf("main.go 缺 config_schemas:\n%s", mainGo)
	}

	// go.mod 必须锁到真实发布版本（B 方案：外部项目默认能 tidy 通，不靠 replace）
	// 写成 v0.0.0 会把"没发布"的成本转嫁给每个新作者：tidy 直接失败。
	// 注意这里断言的是**模块版本**（sdkModuleVersion），不是握手号 types.SDKVersion。
	gm, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	wantReq := "github.com/waylondev/loom/sdk v" + sdkModuleVersion
	if !strings.Contains(string(gm), wantReq) {
		t.Errorf("go.mod 应 require 真实模块版本 %q，实际:\n%s", wantReq, gm)
	}

	// plugin.yaml 不含 readOnly/guard（ADR-027）
	py, _ := os.ReadFile(filepath.Join(dir, "plugin.yaml"))
	if strings.Contains(string(py), "readOnly") || strings.Contains(string(py), "guard") {
		t.Errorf("plugin.yaml 不得含授权字段（ADR-027）:\n%s", py)
	}
}

// TestMainGoTemplateCompiles 验证三种 kind 的 main.go 模板生成的代码语法合法
// （trailing comma 是历史 bug 源，直接断言生成串的复合字面量语法）。
func TestMainGoTemplateCompiles(t *testing.T) {
	for _, kind := range []string{"db", "mq", "file"} {
		code := mainGoTemplate(kind, "x")
		// 能力数组每个元素后须有逗号（含末行）
		if !strings.Contains(code, "\",\n") {
			t.Errorf("%s: capability list 缺 trailing comma", kind)
		}
		// config_schemas map 值后须有逗号
		if !strings.Contains(code, "json.RawMessage(`{") {
			t.Errorf("%s: config_schemas 缺失", kind)
		}
		if !strings.Contains(code, "`),") {
			t.Errorf("%s: config_schemas map 缺 trailing comma", kind)
		}
	}
}

// TestDefaultCaps 验证默认能力集与 schema.inferCaps 对齐。
func TestDefaultCaps(t *testing.T) {
	if got := defaultCaps("db"); len(got) != 3 || got[0] != "db.query" {
		t.Errorf("db caps = %v", got)
	}
	if got := defaultCaps("mq"); len(got) != 2 || got[0] != "mq.consume" {
		t.Errorf("mq caps = %v", got)
	}
	if got := defaultCaps("file"); len(got) != 4 || got[0] != "file.list" {
		t.Errorf("file caps = %v", got)
	}
}

// TestReconcileManifest 验证 plugin.yaml ↔ 二进制 manifest 的对账（ADR-048）：
// 一致则通过，任一项不一致必须返回指明字段的差异（而不是笼统的 "不匹配"）。
func TestReconcileManifest(t *testing.T) {
	base := pluginYAML{Kind: "db", Driver: "mydb", Version: "0.1.0", SDKVersion: "0.2.0",
		Capabilities: []string{"db.query", "db.write"}}
	m := &registry.Manifest{Kind: "db", Driver: "mydb", Version: "0.1.0", SDKVersion: "0.2.0",
		Capabilities: []string{"db.write", "db.query"}} // 顺序不同，仍应一致

	if err := reconcileManifest(&base, m); err != nil {
		t.Fatalf("一致的两处声明不该报错: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*pluginYAML, *registry.Manifest)
		want string
	}{
		{"kind/driver", func(p *pluginYAML, m *registry.Manifest) { m.Driver = "other" }, "kind/driver: plugin.yaml=db:mydb manifest=db:other"},
		{"version", func(p *pluginYAML, m *registry.Manifest) { m.Version = "0.2.0" }, `version: plugin.yaml="0.1.0" manifest="0.2.0"`},
		{"sdkVersion", func(p *pluginYAML, m *registry.Manifest) { m.SDKVersion = "0.9.0" }, `sdkVersion: plugin.yaml="0.2.0" manifest="0.9.0"`},
		{"caps 仅 manifest", func(p *pluginYAML, m *registry.Manifest) {
			m.Capabilities = []string{"db.query", "db.write", "db.schema"}
		}, "capabilities: 仅在 manifest db.schema"},
		{"caps 仅 yaml", func(p *pluginYAML, m *registry.Manifest) {
			m.Capabilities = []string{"db.query"}
		}, "capabilities: 仅在 plugin.yaml db.write"},
	}
	for _, c := range cases {
		p := base
		mm := *m
		c.mut(&p, &mm)
		err := reconcileManifest(&p, &mm)
		if err == nil {
			t.Errorf("%s: 期望报错", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 差异描述应含 %q，实际 %q", c.name, c.want, err.Error())
		}
	}
}

// TestBuildFailHint 断言 go.sum 缺失时 build 失败信息带「下一步」（09 §8.49）：
// 骨架开箱无 go.sum，原始 go 输出只说 missing go.sum entry，不说怎么修。
func TestBuildFailHint(t *testing.T) {
	out := "main.go:24:2: missing go.sum entry for module providing package github.com/waylondev/loom/sdk/types"
	if hint := buildFailHint(out); !strings.Contains(hint, "go mod tidy") {
		t.Fatalf("missing go.sum 失败应提示 go mod tidy，实际 %q", hint)
	}
	// 其它构建失败不硬塞无关提示。
	if hint := buildFailHint("undefined: foo"); hint != "" {
		t.Fatalf("非 go.sum 失败不应附加提示，实际 %q", hint)
	}
}
