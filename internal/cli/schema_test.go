package cli

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestSchemaCarriesDeclarations 断言自省视图承载完整声明面（ADR-046）：
// audit_class（审计分类，不是权限）、boundaries（边界参数）、plugin（能力来源），
// 且与命令树同源——内建兜底能力在 schema 里也可见。
func TestSchemaCarriesDeclarations(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要构建 db-file 插件")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dsn := strings.ReplaceAll(filepath.Join(home, "demo.db"), `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn))

	// 只读能力 → audit_class read；写能力 → write。二者都不是"权限"。
	out, _ := runCLI("--home", home, "schema", "db.query")
	q := parseEnv(t, out)["result"].(map[string]any)
	if q["audit_class"] != "read" {
		t.Errorf("db.query audit_class=%v (want read)", q["audit_class"])
	}
	if q["plugin"] != "db:file" {
		t.Errorf("db.query plugin=%v (want db:file)", q["plugin"])
	}
	out, _ = runCLI("--home", home, "schema", "db.write")
	w := parseEnv(t, out)["result"].(map[string]any)
	if w["audit_class"] != "write" {
		t.Errorf("db.write audit_class=%v (want write)", w["audit_class"])
	}
	// ADR-027：仍然不许出现授权字段。
	for _, f := range []string{"readonly", "writable", "policy", "write"} {
		if _, has := w[f]; has {
			t.Errorf("schema must not carry authorization field %q: %v", f, w)
		}
	}

	// 内建兜底（file.*）在无 file 实例时也进 schema，并带边界声明——
	// 这正是"命令树与自省两份扫描器"曾经漂移的地方（ADR-046 已合并）。
	out, _ = runCLI("--home", home, "schema", "file.write")
	fw := parseEnv(t, out)["result"].(map[string]any)
	if fw == nil {
		t.Fatalf("file.write 应在 schema 中（命令树有它）")
	}
	if fw["audit_class"] != "write" {
		t.Errorf("file.write audit_class=%v (want write)", fw["audit_class"])
	}
	bs, _ := fw["boundaries"].([]any)
	if len(bs) != 1 {
		t.Fatalf("file.write boundaries=%v (want path/root)", fw["boundaries"])
	}
	b0, _ := bs[0].(map[string]any)
	if b0["param"] != "path" || b0["source"] != "root" {
		t.Errorf("boundary 声明错: %v", b0)
	}
}

// TestSchemaPluginCarriesDeclarations 断言 `schema plugin <ref>` 与 `plugin show`
// 读的是同一份声明面（ADR-046）——两者字段集不一致就是漂移。
func TestSchemaPluginCarriesDeclarations(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要构建 db-file 插件")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	// 不依赖 config：schema plugin 直接读 manifest。
	out, _ := runCLI("--home", home, "schema", "plugin", "db:file")
	res := parseEnv(t, out)["result"].(map[string]any)
	for _, f := range []string{"capabilities", "config_schemas", "output_schemas", "write_capabilities"} {
		if _, has := res[f]; !has {
			t.Errorf("schema plugin 缺字段 %q（应与 plugin show 一致）: %v", f, res)
		}
	}
}
