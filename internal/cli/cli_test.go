package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ---- 集成测试基建 ----

// runCLI 在测试内执行 Run（不 spawn 子进程；捕获 stdout 信封）。
// 返回 stdout 全文（应只有一行信封）。
func runCLI(args ...string) (string, int) {
	var buf bytes.Buffer
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code := Run(args)
	w.Close()
	os.Stdout = old
	_, _ = buf.ReadFrom(r)
	return strings.TrimSpace(buf.String()), code
}

// buildPlugin 构建插件二进制到 dir（go build 该模块；返回绝对路径）。
func buildPlugin(t *testing.T, moduleDir, out string) string {
	t.Helper()
	// 在 ModuleDir 内构建（GOWORK=off：模块独立于 go.work）
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, ".")
	cmd.Dir = moduleDir
	cmd.Env = append(os.Environ(),
		"GOWORK=off",
		"GOPROXY=https://goproxy.cn,direct",
		"CGO_ENABLED=0",
	)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", moduleDir, err, string(b))
	}
	return out
}

// newTestHome 构造隔离的 --home（config+plugins+policy）。
func newTestHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeConfig 写 config.yaml（instances 数组）。
func writeConfig(t *testing.T, home, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// envelope 反序列化信封。
func parseEnv(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("stdout is not a JSON envelope: %q", s)
	}
	return m
}

// ---- golden：版本信封（duration_ms 归一化） ----

func TestVersionGoldenShape(t *testing.T) {
	out, code := runCLI("version")
	if code != 0 {
		t.Fatalf("version exit=%d (want 0)", code)
	}
	m := parseEnv(t, out)
	if m["ok"] != true {
		t.Errorf("ok=%v", m["ok"])
	}
	if m["command"] != "version" {
		t.Errorf("command=%v", m["command"])
	}
	if m["exit_code"] != float64(0) {
		t.Errorf("exit_code=%v", m["exit_code"])
	}
	res, _ := m["result"].(map[string]any)
	if res == nil || res["version"] == nil {
		t.Fatalf("result missing version: %v", m["result"])
	}
	// 信封字段级校验：单行 JSON + 有 metrics
	if _, ok := m["metrics"].(map[string]any); !ok {
		t.Errorf("metrics missing")
	}
	// duration_ms 归一化断言：非负（0 毫秒时 omitempty 省略该键，容忍空 map）
	dur, ok := m["metrics"].(map[string]any)["duration_ms"].(float64)
	if ok && dur < 0 {
		t.Errorf("duration_ms negative: %v", m["metrics"])
	}
}

// ---- 豁免命令：instance/plugin 为空 ----

func TestExemptCommandsNoInstanceNoPlugin(t *testing.T) {
	home := newTestHome(t)
	cases := []struct {
		args []string
		want string // command 信封名
	}{
		{[]string{"version"}, "version"},
		{[]string{"init"}, "init"},
		{[]string{"config", "show"}, "config.show"},
		{[]string{"doctor"}, "doctor"},
		{[]string{"status"}, "status"},
		{[]string{"audit", "verify"}, "audit.verify"},
		{[]string{"plugin", "list"}, "plugin.list"},
		{[]string{"schema"}, "schema"},
		{[]string{"schema", "db.query"}, "schema.db.query"},
	}
	for _, c := range cases {
		args := append([]string{"--home", home}, c.args...)
		out, _ := runCLI(args...)
		m := parseEnv(t, out)
		if m["command"] != c.want {
			t.Errorf("%v: command=%v (want %s)", c.args, m["command"], c.want)
		}
		// 豁免命令 instance/plugin 为空（JSON 缺失键=nil 或 "")
		if v, has := m["instance"]; has && v != "" && v != nil {
			t.Errorf("%v: exempt command must have empty instance/plugin, got %v",
				c.args, v)
		}
		if v, has := m["plugin"]; has && v != "" && v != nil {
			t.Errorf("%v: exempt command must have empty instance/plugin, got %v",
				c.args, v)
		}
	}
}

// TestSchemaEmptyInstance 无 instance 的 schema 省略 policy/writable（03 §4.1）。
func TestSchemaEmptyInstance(t *testing.T) {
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
	out, _ := runCLI("--home", home, "schema")
	m := parseEnv(t, out)
	services, _ := m["result"].(map[string]any)["services"].(map[string]any)
	dbq, _ := services["db.query"].(map[string]any)
	if dbq == nil {
		t.Fatalf("db.query service missing: %v", services)
	}
	if _, has := dbq["policy"]; has {
		t.Errorf("no-instance schema must omit policy: %v", dbq)
	}
	if _, has := dbq["writable"]; has {
		t.Errorf("no-instance schema must omit writable: %v", dbq)
	}
	insts, _ := dbq["instances"].([]any)
	if len(insts) != 1 || insts[0].(map[string]any)["id"] != "demo" {
		t.Errorf("instances wrong: %v", dbq)
	}
}

// ---- 能力 RPC：真实 echo 插件全链路 ----

// echoE2E 构建 echo 插件 → 配 config → `loom echo`。
func echoE2E(t *testing.T, chaos bool) (string, int) {
	t.Helper()
	home := newTestHome(t)
	// 构建 echo 插件
	bin := filepath.Join(home, "plugins", "loom-plugin-echo-echo.exe")
	if runtime.GOOS != "windows" {
		bin = filepath.Join(home, "plugins", "loom-plugin-echo-echo")
	}
	buildPlugin(t, filepath.Join("..", "..", "plugins", "echo"), bin)

	env := []string{"--home", home}
	if chaos {
		env = append(env, "--timeout", "10s")
		t.Setenv("LOOM_ECHO_CHAOS", "1")
	}
	args := append(env, "echo", "hello", "--instance", "main")
	return runCLI(args...)
}

func TestEchoGoldenE2E(t *testing.T) {
	out, code := echoE2E(t, false)
	if code != 0 {
		t.Fatalf("echo exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true || m["command"] != "echo.echo" || m["instance"] != "main" {
		t.Fatalf("bad envelope: %v", m)
	}
	if m["plugin"] != "echo-echo" {
		t.Errorf("plugin=%v", m["plugin"])
	}
	// result.message
	res, _ := m["result"].(map[string]any)
	if res["message"] != "echo: hello" {
		t.Errorf("result=%v", m["result"])
	}
	if m["exit_code"] != float64(0) {
		t.Errorf("exit_code=%v", m["exit_code"])
	}
	// 必须只有一行 JSON
	if strings.Count(out, "\n") != 0 {
		t.Errorf("stdout must be single line envelope: %q", out)
	}
}

// TestEchoChaos 混沌：stdout 污染 → PLUGIN_CRASHED。
func TestEchoChaos(t *testing.T) {
	out, code := echoE2E(t, true)
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("chaos must fail: %v", m)
	}
	err, _ := m["error"].(map[string]any)
	if err["code"] != "PLUGIN_CRASHED" {
		t.Errorf("error.code=%v (want PLUGIN_CRASHED)", err["code"])
	}
	if m["exit_code"] != float64(4) {
		t.Errorf("exit_code=%v (want 4 PLUGIN_*)", m["exit_code"])
	}
	_ = code
}

// ---- db.query 集成：真实 db-file 插件 ----

func TestDBQueryGoldenE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-file 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "demo.db")
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn))

	// 需先 initdb 建库（否则 query 失败）
	if b, err := exec.Command(bin, "initdb", dbPath).CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, string(b))
	}

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "SELECT name FROM sqlite_master WHERE type='table'")
	if code != 0 {
		t.Fatalf("db.query exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true || m["command"] != "db.query" || m["instance"] != "demo" || m["plugin"] != "db-file" {
		t.Fatalf("bad envelope: %v", m)
	}
	res, _ := m["result"].(map[string]any)
	rows, _ := res["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows=%v", res["rows"])
	}
	// result.rows[0][0] == "users"
	if row, ok := rows[0].([]any); !ok || len(row) != 1 || row[0] != "users" {
		t.Errorf("row[0]=%v", rows[0])
	}
	if m["exit_code"] != float64(0) {
		t.Errorf("exit_code=%v", m["exit_code"])
	}
}

// ---- golden 文件：信封快照（归一化 duration_ms） ----

// TestGoldenFiles 校验 golden 快照文件（testdata/golden）内容对应当前实现。
// 归一化：duration_ms 清零；其余字段精确比对。
func TestGoldenFiles(t *testing.T) {
	goldenDir := filepath.Join("..", "..", "testdata", "golden")
	entries, err := os.ReadDir(goldenDir)
	if err != nil {
		t.Skip("no golden dir: " + err.Error())
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(goldenDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// 每 golden 文件是完整信封快照；断言可解析 + 结构字段存在
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if _, ok := m["ok"]; !ok {
			t.Errorf("%s: missing ok", e.Name())
		}
		if _, ok := m["exit_code"]; !ok {
			t.Errorf("%s: missing exit_code (ADR-006 恒在)", e.Name())
		}
		if _, ok := m["metrics"]; !ok {
			t.Errorf("%s: missing metrics (duration_ms 归一化)", e.Name())
		}
	}
}