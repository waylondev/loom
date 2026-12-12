package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// write 写临时 config 并加载。
func write(t *testing.T, body string) (*File, error) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

// ---- 02 §4 配置面：映射形态 + 裸写 plugin 引用 ----

// TestLoadDocExampleShape 严格照 02 §4 样例写（映射形态 + plugin: db-postgres）必须可加载。
func TestLoadDocExampleShape(t *testing.T) {
	f, err := write(t, `version: 1
instances:
  prod-pg:
    plugin: db-postgres
    root: ""
    config:
      dsn: "env:PROD_PG_DSN"
      sslmode: "verify-full"
  events-test:
    plugin: mq-kafka
    config:
      brokers: ["env:KAFKA_BROKERS"]
  uploads:
    plugin: file-sftp
    root: "/srv/uploads"
    config:
      host: "env:SFTP_HOST"
`)
	if err != nil {
		t.Fatalf("02 §4 样例必须可加载: %v", err)
	}
	if len(f.Instances) != 3 {
		t.Fatalf("instances=%d want 3", len(f.Instances))
	}
	byID := map[string]Instance{}
	for _, in := range f.Instances {
		byID[in.ID] = in
	}
	pg, ok := byID["prod-pg"]
	if !ok {
		t.Fatalf("prod-pg missing: %+v", f.Instances)
	}
	if pg.Plugin != "db-postgres" || pg.Config["dsn"] != "env:PROD_PG_DSN" {
		t.Errorf("prod-pg=%+v", pg)
	}
	if up := byID["uploads"]; up.Root != "/srv/uploads" {
		t.Errorf("uploads root=%q", up.Root)
	}
}

// TestLoadArrayShapeStillWorks 数组形态向后兼容（既有 config 不迁移）。
func TestLoadArrayShapeStillWorks(t *testing.T) {
	f, err := write(t, `version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '/tmp/demo.db'
`)
	if err != nil {
		t.Fatalf("array shape must load: %v", err)
	}
	if len(f.Instances) != 1 || f.Instances[0].ID != "demo" {
		t.Fatalf("instances=%+v", f.Instances)
	}
}

// TestLoadMapShapeKeepsExplicitID 映射形态里若显式写 id，以显式值为准（不覆盖）。
func TestLoadMapShapeKeepsExplicitID(t *testing.T) {
	f, err := write(t, `version: 1
instances:
  alias:
    id: real-id
    plugin: db-file
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Instances) != 1 || f.Instances[0].ID != "real-id" {
		t.Fatalf("instances=%+v", f.Instances)
	}
}

// TestLoadEmptyInstances 空 instances（init 生成的骨架）可加载。
func TestLoadEmptyInstances(t *testing.T) {
	for _, body := range []string{"version: 1\ninstances: []\n", "version: 1\ninstances: {}\n", "version: 1\n"} {
		if _, err := write(t, body); err != nil {
			t.Errorf("body %q: %v", body, err)
		}
	}
}

// ---- ParsePluginRef：两种写法等价 ----

func TestParsePluginRefForms(t *testing.T) {
	cases := []struct {
		ref    string
		kind   string
		driver string
		bad    bool
	}{
		{"db:postgres", "db", "postgres", false},
		{"db-postgres", "db", "postgres", false}, // 02 §4 裸写
		{"mq-kafka", "mq", "kafka", false},
		{"file-sftp", "file", "sftp", false},
		{"cache-memory", "cache", "memory", false},
		{"cache:memory", "cache", "memory", false},
		{"echo-echo", "echo", "echo", false},
		{":echo", "echo", "echo", false}, // 省略 kind，driver 即 kind
		{"db-postgres-v2", "db", "postgres-v2", false},
		// ADR-041（元驱动）：kind 不再枚举白名单，任意合法段名都接受。
		{"nosuch-kind", "nosuch", "kind", false},
		{"nosuch:postgres", "nosuch", "postgres", false},
		{":postgres", "postgres", "postgres", false}, // driver 是合法段名，可推断为 kind
		{"vector:pg", "vector", "pg", false},
		{"", "", "", true},
		{"db:", "", "", true},
		{"postgres", "", "", true}, // 无分隔符
	}
	for _, c := range cases {
		k, d, err := ParsePluginRef(c.ref)
		if c.bad {
			if err == nil {
				t.Errorf("%q: want error, got %s/%s", c.ref, k, d)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.ref, err)
			continue
		}
		if k != c.kind || d != c.driver {
			t.Errorf("%q → %s/%s want %s/%s", c.ref, k, d, c.kind, c.driver)
		}
	}
}

// ---- Validate：id 唯一性与引用格式 ----

// TestValidKind 断言 kind 段名规则（全仓唯一一份，ADR-043 复用）：
// 非空、仅 [a-z0-9_-]；'.' 留给能力名，因此不允许出现在 kind 里。
func TestValidKind(t *testing.T) {
	good := []string{"db", "mq", "file", "cache", "echo", "vector", "my_kind", "k8s-v2"}
	for _, k := range good {
		if !ValidKind(k) {
			t.Errorf("ValidKind(%q) = false, want true", k)
		}
	}
	bad := []string{"", "DB", "db.query", "db!", "db q", "-", "kind."}
	for _, k := range bad {
		if ValidKind(k) {
			t.Errorf("ValidKind(%q) = true, want false", k)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	bad := []string{
		"version: 1\ninstances:\n  - plugin: db-file\n",                                            // 缺 id（数组形态）
		"version: 1\ninstances:\n  - id: a\n    plugin: db-file\n  - id: a\n    plugin: db-file\n", // 重复 id
		"version: 1\ninstances:\n  - id: a\n    plugin: \"\"\n",                                    // 空引用
	}
	for _, body := range bad {
		if _, err := write(t, body); err == nil {
			t.Errorf("want error for body:\n%s", body)
		}
	}
}

// ---- root 归属：config 字段是权威位置（02 §4 / 04 §4.3 / 05 §1.7） ----

// TestRootFromConfigField 验证 root 写在 instance.config 下能被读到（文档样例形态），
// 顶层 root 亦可用；两者一致，且空白串归一为未配置。
func TestRootFromConfigField(t *testing.T) {
	body := "version: 1\ninstances:\n" +
		"  - id: up\n    plugin: file:sftp\n    config:\n      host: h\n      root: \"/srv/uploads\"\n" +
		"  - id: top\n    plugin: file:sftp\n    root: \"/srv/top\"\n" +
		"  - id: blank\n    plugin: file:sftp\n    config:\n      root: \"  \"\n"
	f, err := write(t, body)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := map[string]string{"up": "/srv/uploads", "top": "/srv/top", "blank": ""}
	for _, inst := range f.Instances {
		if got := want[inst.ID]; inst.Root != got {
			t.Errorf("instance %s root = %q, want %q", inst.ID, inst.Root, got)
		}
	}
}

// TestExpandEnvRefs（ADR-105）：`${NAME}` 展开；未定义即报错并点名变量；
// `$1` / `$$` / 裸 `$` 不展开（SQL 与 Redis 里天天出现）。
func TestExpandEnvRefs(t *testing.T) {
	t.Setenv("LOOM_TEST_DSN", "C:/tmp/x.db")
	cases := []struct {
		in      string
		want    string
		wantErr string
	}{
		{in: "C:/tmp/x.db", want: "C:/tmp/x.db"},
		{in: "${LOOM_TEST_DSN}", want: "C:/tmp/x.db"},
		{in: "file:${LOOM_TEST_DSN}", want: "file:C:/tmp/x.db"},
		{in: "$1", want: "$1"},
		{in: "SELECT $$", want: "SELECT $$"},
		{in: "$", want: "$"},
		{in: "${LOOM_TEST_UNSET_VAR}", wantErr: "LOOM_TEST_UNSET_VAR"},
		{in: "${LOOM_TEST_DSN", wantErr: "未闭合"},
		{in: "${}", wantErr: "空的"},
	}
	for _, c := range cases {
		got, err := expandEnvRefs(c.in)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("expandEnvRefs(%q) err=%v，期望含 %q", c.in, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("expandEnvRefs(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("expandEnvRefs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestEnvRefNotTurnedIntoFileName：未定义变量必须 CONFIG_INVALID 级失败，
// 而不是把 `${VAR}` 当文件路径（那会静默造出一个空库、探活全绿）。
func TestEnvRefNotTurnedIntoFileName(t *testing.T) {
	body := "version: 1\ninstances:\n  db:\n    plugin: db:file\n    config:\n      dsn: \"${LOOM_TEST_UNDEFINED_DSN}\"\n"
	_, err := write(t, body)
	if err == nil || !strings.Contains(err.Error(), "LOOM_TEST_UNDEFINED_DSN") {
		t.Fatalf("期望报未定义变量，得到 %v", err)
	}
}
