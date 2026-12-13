package config

import (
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
