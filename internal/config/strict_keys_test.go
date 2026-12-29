package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ADR-110 D-07：未知键必须在解析期 fail-closed，不能静默忽略。
// 拼错的键（path: 而非 root:）此前会让配置"看起来生效"，调用时才炸在别处。
func TestUnknownKeysRejected(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"top-level", `version: 1
plugins_dir: /tmp/x
instances: []
`, "未知顶层键 \"plugins_dir\""},
		{"instance root typo", `version: 1
instances:
  - id: a
    plugin: db:file
    path: /tmp/x.db
    config:
      dsn: /tmp/x.db
`, "未知键 \"path\""},
		{"instance plural typo", `version: 1
instances:
  a:
    plugin: db:file
    credential:
      dsn: env:X
`, "未知键 \"credential\""},
	}
	for _, c := range cases {
		_, err := write(t, c.body)
		if err == nil {
			t.Fatalf("%s: 未知键被静默接受", c.name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err=%q want 含 %q", c.name, err.Error(), c.want)
		}
	}
}

// 反向口径：driver 的 config 内容是自由形态（由插件自述），不得被顶层键校验误伤。
func TestDriverConfigKeysNotPoliced(t *testing.T) {
	f, err := write(t, `version: 1
instances:
  - id: a
    plugin: db:file
    config:
      dsn: /tmp/x.db
      anything_goes: [1, 2]
      nested: {a: b}
`)
	if err != nil {
		t.Fatalf("driver config 不应被键校验拒绝: %v", err)
	}
	if len(f.Instances) != 1 {
		t.Fatalf("instances=%d", len(f.Instances))
	}
}

// TestCapabilityDeclUnknownKeyRejected（ADR-136）：能力级键也要 fail-closed。
// `deprected: true` 这种拼写此前会被静默忽略——命令照常出现，只是永远不带"已废弃"
// 标记，而写的人以为标上了。
func TestCapabilityDeclUnknownKeyRejected(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	inline := write(`version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      http.list_pets:
        input: {"type":"object","properties":{"limit":{"type":"string"}}}
        deprected: true
`)
	if _, err := Load(inline); err == nil || !strings.Contains(err.Error(), "未知键 \"deprected\"") {
		t.Fatalf("内联 capabilities 的拼错键未被拒绝: %v", err)
	}

	// capabilities_file 是同一个东西的另一个存放位置，同一份规则。
	cf := filepath.Join(dir, "caps.yaml")
	if err := os.WriteFile(cf, []byte(`capabilities:
  http.list_pets:
    input: {"type":"object"}
    descrption: "拼错"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	viaFile := write(`version: 1
instances:
  pets:
    plugin: http:raw
    capabilities_file: ` + cf + "\n")
	if _, err := Load(viaFile); err == nil || !strings.Contains(err.Error(), "未知键 \"descrption\"") {
		t.Fatalf("capabilities_file 的拼错键未被拒绝: %v", err)
	}

	// 正确拼写必须通过（别把新键本身也挡掉）。
	okPath := write(`version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      http.list_pets:
        input: {"type":"object"}
        description: "列出宠物"
        deprecated: true
        write: false
`)
	if _, err := Load(okPath); err != nil {
		t.Fatalf("合法的新键被误挡: %v", err)
	}
}
