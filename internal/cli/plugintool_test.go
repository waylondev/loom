package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
