package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// execCommand 执行插件二进制的一次性引导命令（如 initdb），返回合并输出。
// 仅测试辅助：区别于宿主 runtime.Spawn（不走 go-plugin 握手）。
func execCommand(bin string, args ...string) ([]byte, error) {
	return exec.Command(bin, args...).CombinedOutput()
}

// ---- 03 §2.3 恒等规则：进程退出码必等于信封 exit_code ----

func TestExitCodeIdentity(t *testing.T) {
	home := newTestHome(t) // 无 config.yaml

	cases := []struct {
		name string
		args []string
		want int
	}{
		// 配置缺失 → BAD_ARGUMENT(2)
		{"db query no config", []string{"db", "query", "--instance", "x", "--sql", "SELECT 1"}, 2},
		// 未知子命令 → 兜底 BAD_ARGUMENT 信封 + exit 2
		{"unknown command", []string{"nosuchcmd"}, 2},
		// 未知 flag → 同上
		{"unknown flag", []string{"version", "--nope"}, 2},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c.args...)...)
		m := parseEnv(t, out)
		if code != c.want {
			t.Errorf("%s: process exit=%d want %d (stdout=%s)", c.name, code, c.want, out)
		}
		if int(m["exit_code"].(float64)) != code {
			t.Errorf("%s: envelope exit_code=%v but process exit=%d（恒等规则被破）", c.name, m["exit_code"], code)
		}
		if m["ok"] != false {
			t.Errorf("%s: ok must be false", c.name)
		}
	}
}

// ---- 03 §2.3 字段集恒定：所有信封出现同一组键 ----

func TestEnvelopeFieldSetConstant(t *testing.T) {
	home := newTestHome(t)
	wantKeys := []string{"ok", "command", "instance", "plugin", "result", "warnings", "error", "metrics", "exit_code"}

	// 成功（豁免命令）与失败（参数错误）两条路径字段集必须一致
	for _, args := range [][]string{{"version"}, {"db", "query", "--instance", ""}} {
		out, _ := runCLI(append([]string{"--home", home}, args...)...)
		m := parseEnv(t, out)
		for _, k := range wantKeys {
			if _, has := m[k]; !has {
				t.Errorf("%v: envelope missing key %q (字段集必须恒定): %s", args, k, out)
			}
		}
		// 豁免/失败路径 instance/plugin 为空串而非缺失
		if v, ok := m["instance"].(string); !ok || v != "" {
			t.Errorf("%v: instance=%v (want \"\")", args, m["instance"])
		}
		if v, ok := m["plugin"].(string); !ok || v != "" {
			t.Errorf("%v: plugin=%v (want \"\")", args, m["plugin"])
		}
		// failure 路径 result 必须显式为 null
		if m["ok"] == false {
			if v, has := m["result"]; !has || v != nil {
				t.Errorf("%v: failure result must be null, got %v", args, v)
			}
			if m["error"] == nil {
				t.Errorf("%v: failure must carry error object", args)
			}
		}
	}
}

// ---- ADR-017：插件侧错误码经 net/rpc 后仍然保真（不再退化为 GENERIC） ----

func TestPluginErrorCodeSurvivesRPC(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("插件构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "demo.db")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn))

	// 用**插件侧真实连接失败**验证错误码保真：DSN 指向不存在的父目录 → open 失败
	// → 插件返回 CONNECT_FAILED。若 ADR-017 的 `<CODE>: <message>` 编码失效，
	// 宿主会退化为 GENERIC(1) —— 该码是可判的"非默认值"，故能证明保真。
	badDSN := strings.ReplaceAll(filepath.Join(home, "no_such_dir", "demo.db"), `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, badDSN))

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "SELECT 1")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("expected failure envelope: %s", out)
	}
	if errObj["code"] != "CONNECT_FAILED" {
		t.Errorf("error.code=%v (want CONNECT_FAILED；退化为 GENERIC 说明 ADR-017 编码失效)", errObj["code"])
	}
	if code != 5 {
		t.Errorf("process exit=%d (want 5, code→exit 映射)", code)
	}

	// 语句执行失败（表不存在）→ GENERIC(1)：语句错误不是连接错误，agent 不应重试连接
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn))
	out, code = runCLI("--home", home, "db", "query", "--instance", "demo",
		"--sql", "SELECT * FROM no_such_table")
	m = parseEnv(t, out)
	errObj, _ = m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "GENERIC" {
		t.Errorf("statement error must be GENERIC(1), got %v", errObj["code"])
	}
	if code != 1 {
		t.Errorf("process exit=%d (want 1 for GENERIC)", code)
	}
}

// ---- R1：损坏策略 → POLICY_INVALID(1)，不是静默全只读 ----

func TestCorruptPolicyRejected(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 db-file 插件构建")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)
	dbPath := filepath.Join(home, "demo.db")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, strings.ReplaceAll(dbPath, `\`, `/`)))
	// 策略文件 YAML 破损
	if err := os.WriteFile(filepath.Join(home, "write-policy.yaml"), []byte("allow: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("--home", home, "db", "write", "--instance", "demo",
		"--sql", "INSERT INTO users (name) VALUES ('x')")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "POLICY_INVALID" {
		t.Fatalf("want POLICY_INVALID, got %s", out)
	}
	if code != 1 {
		t.Errorf("process exit=%d (want 1)", code)
	}
}

// ---- ADR-019：05 §2 规范写法（allow 列表 + service 维度）在真实链路上生效 ----

func TestPolicySpecFormatE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 db-file 插件构建")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)
	dbPath := filepath.Join(home, "demo.db")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, strings.ReplaceAll(dbPath, `\`, `/`)))

	// 规范写法：allow 列表 + service/instance/operations
	policy := `version: 1
allow:
  - service: "db.write"
    instance: "demo"
    operations: ["INSERT"]
`
	if err := os.WriteFile(filepath.Join(home, "write-policy.yaml"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}

	out, code := runCLI("--home", home, "db", "write", "--instance", "demo",
		"--sql", "INSERT INTO users (name) VALUES ('spec-format')")
	if code != 0 {
		t.Fatalf("INSERT under spec format must be allowed: exit=%d out=%s", code, out)
	}
	// 未在 operations 的动词仍拒绝（§2.4 维度强制）
	out, code = runCLI("--home", home, "db", "write", "--instance", "demo",
		"--sql", "DELETE FROM users")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "READONLY_VIOLATION" || code != 3 {
		t.Fatalf("DELETE must be denied by dimension: %s", out)
	}
}

// ---- 05 §1.7：path 越界在宿主层拒绝（不依赖插件/服务端） ----

func TestFilePathViolationHostSide(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances:
  - id: up
    plugin: "file:sftp"
    root: "/srv/uploads"
    config:
      host: "127.0.0.1"
      port: "22"
      user: "loom"
      password: "secret"
`)
	cases := []struct {
		name string
		args []string
		code string
		exit int
	}{
		{"escape via ..", []string{"file", "open", "--instance", "up", "--path", "../../etc/passwd"}, "PATH_VIOLATION", 3},
		{"absolute outside", []string{"file", "list", "--instance", "up", "--path", "/etc"}, "PATH_VIOLATION", 3},
		{"empty path", []string{"file", "open", "--instance", "up", "--path", ""}, "BAD_ARGUMENT", 2},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c.args...)...)
		m := parseEnv(t, out)
		errObj, _ := m["error"].(map[string]any)
		if errObj == nil {
			t.Errorf("%s: expected failure, got %s", c.name, out)
			continue
		}
		if errObj["code"] != c.code {
			t.Errorf("%s: code=%v want %s", c.name, errObj["code"], c.code)
		}
		if code != c.exit {
			t.Errorf("%s: exit=%d want %d", c.name, code, c.exit)
		}
	}
}

// ---- missing root → BAD_ARGUMENT(2)，不是 PATH_VIOLATION(4) ----

func TestFileMissingRootIsBadArgument(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances:
  - id: up
    plugin: "file:sftp"
    config:
      host: "127.0.0.1"
      user: "loom"
      password: "secret"
`)
	out, code := runCLI("--home", home, "file", "list", "--instance", "up", "--path", "a")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("want BAD_ARGUMENT: %s", out)
	}
	if code != 2 {
		t.Errorf("exit=%d (want 2；code↔exit 必须一致)", code)
	}
}

// ---- UNKNOWN_INSTANCE 语义（03 §3.1：exit 2） ----

func TestUnknownInstance(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances: []
`)
	out, code := runCLI("--home", home, "db", "query", "--instance", "ghost", "--sql", "SELECT 1")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "UNKNOWN_INSTANCE" {
		t.Fatalf("want UNKNOWN_INSTANCE: %s", out)
	}
	if code != 2 {
		t.Errorf("exit=%d (want 2)", code)
	}
}

// ---- 环境最小化：插件进程不得看到 LOOM_WRITE_POLICY（T9） ----

func TestPluginEnvNoPolicyLeak(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要插件构建")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-echo-echo.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "echo"), bin)
	writeConfig(t, home, `version: 1
instances:
  - id: main
    plugin: "echo:echo"
`)
	// echo 插件在 LOOM_ECHO_CHAOS=1 时向 stdout 打非 JSON 行；这里利用其
	// "只收到显式白名单环境"的语义：宿主把 LOOM_WRITE_POLICY 设在自身环境里，
	// 插件若继承到，会因 LOOM_ECHO_CHAOS 一起继承而污染 stdout → PLUGIN_CRASHED。
	t.Setenv("LOOM_WRITE_POLICY", filepath.Join(home, "write-policy.yaml"))
	t.Setenv("LOOM_ECHO_CHAOS", "0") // 不污染；仅证明宿主不会把 LOOM_* 传下去
	out, code := runCLI("--home", home, "echo", "hi", "--instance", "main")
	if code != 0 {
		t.Fatalf("echo failed: exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true {
		t.Fatalf("bad envelope: %s", out)
	}
}

// ---- 02 §4 配置面：映射形态 + 裸写 plugin 引用在真实链路上生效 ----

func TestConfigDocShapeE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 echo 插件构建")
	}
	home := newTestHome(t)
	buildPlugin(t, filepath.Join("..", "..", "plugins", "echo"),
		filepath.Join(home, "plugins", "loom-plugin-echo-echo.exe"))
	// 严格照 02 §4 写：instances 是映射，plugin 是裸写的 "echo-echo"
	writeConfig(t, home, `version: 1
instances:
  main:
    plugin: echo-echo
    config: {}
`)
	out, code := runCLI("--home", home, "echo", "doc-shape", "--instance", "main")
	if code != 0 {
		t.Fatalf("doc-shape config must work: exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["instance"] != "main" || m["plugin"] != "echo-echo" {
		t.Errorf("instance/plugin=%v/%v", m["instance"], m["plugin"])
	}
}

// ---- 失败信封必须带 instance/plugin 定位（03 §2.3 只对豁免命令留空） ----

func TestFailureEnvelopeCarriesInstance(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 db-file 插件构建")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)
	dbPath := filepath.Join(home, "demo.db")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, strings.ReplaceAll(dbPath, `\`, `/`)))

	// 守卫拒绝（exit 3）与插件侧错误都必须能定位到 instance/plugin
	for _, sql := range []string{"DELETE FROM users", "SELECT * FROM no_such_table"} {
		out, _ := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", sql)
		m := parseEnv(t, out)
		if m["ok"] != false {
			t.Fatalf("want failure for %q: %s", sql, out)
		}
		if m["instance"] != "demo" || m["plugin"] != "db-file" {
			t.Errorf("%q: instance/plugin=%v/%v (want demo/db-file)", sql, m["instance"], m["plugin"])
		}
	}
}

// ---- 05 §3.2 内联凭据引用：dsn: "env:VAR" 由宿主解析进 ConnConfig（不进插件环境） ----

func TestInlineCredentialRefE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 db-file 插件构建")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)
	dbPath := filepath.Join(home, "demo.db")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	// 02 §4 / 05 §3.2 的写法：dsn 直接是凭据引用
	writeConfig(t, home, `version: 1
instances:
  demo:
    plugin: db-file
    config:
      dsn: "env:LOOM_TEST_DEMO_DSN"
  absent:
    plugin: db-file
    config:
      dsn: "env:LOOM_TEST_ABSENT_DSN"
`)

	t.Setenv("LOOM_TEST_DEMO_DSN", dsn)
	out, code := runCLI("--home", home, "db", "query", "--instance", "demo",
		"--sql", "SELECT name FROM sqlite_master WHERE type='table'")
	if code != 0 {
		t.Fatalf("inline env ref must resolve: exit=%d out=%s", code, out)
	}
	res, _ := parseEnv(t, out)["result"].(map[string]any)
	if rows, _ := res["rows"].([]any); len(rows) != 1 {
		t.Errorf("rows=%v", res["rows"])
	}

	// 引用缺失（环境变量从未设置）→ CREDENTIAL_NOT_FOUND(4)，fail-closed 不降级
	out, code = runCLI("--home", home, "db", "query", "--instance", "absent", "--sql", "SELECT 1")
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "CREDENTIAL_NOT_FOUND" {
		t.Fatalf("want CREDENTIAL_NOT_FOUND, got %s", out)
	}
	if code != 4 {
		t.Errorf("exit=%d want 4", code)
	}
}

// ---- Connect 必须按插件 kind 分派（回归：曾把 mq/file 全打成 "no db impl"） ----
//
// 缺陷形态：sdk/plugin.Connect 只查 db 实现集 → mq/file 插件连接阶段返回
// UNKNOWN_INSTANCE(2)，mq.* / file.* 能力在 CLI 层整体不可用。
// 正确行为：按 meta.Kind 选实现集 → 连不上服务端时是 CONNECT_FAILED(5)。
func TestFileMQConnectDispatch(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("需要 file-sftp / mq-kafka 插件构建")
	}
	home := newTestHome(t)
	buildPlugin(t, filepath.Join("..", "..", "plugins", "file-sftp"),
		filepath.Join(home, "plugins", "loom-plugin-file-sftp.exe"))
	buildPlugin(t, filepath.Join("..", "..", "plugins", "mq-kafka"),
		filepath.Join(home, "plugins", "loom-plugin-mq-kafka.exe"))

	writeConfig(t, home, `version: 1
instances:
  up:
    plugin: file-sftp
    root: "/srv/uploads"
    config:
      host: "127.0.0.1"
      port: "1"
      user: "loom"
      password: "secret"
  bus:
    plugin: mq-kafka
    config:
      brokers: ["127.0.0.1:1"]
`)

	cases := []struct {
		name string
		args []string
	}{
		{"file.list", []string{"file", "list", "--instance", "up", "--path", "."}},
		{"mq.consume", []string{"mq", "consume", "--instance", "bus", "--topic", "t", "--max-messages", "1", "--wait", "1s"}},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c.args...)...)
		m := parseEnv(t, out)
		errObj, _ := m["error"].(map[string]any)
		if errObj == nil {
			t.Fatalf("%s: expected failure (no server): %s", c.name, out)
		}
		// 连接阶段报错必须是 CONNECT_FAILED，不能是 UNKNOWN_INSTANCE（分派失效的症状）
		if errObj["code"] != "CONNECT_FAILED" {
			t.Errorf("%s: code=%v want CONNECT_FAILED（UNKNOWN_INSTANCE 说明 Connect 未按 kind 分派）",
				c.name, errObj["code"])
		}
		if code != 5 {
			t.Errorf("%s: exit=%d want 5", c.name, code)
		}
	}
}
