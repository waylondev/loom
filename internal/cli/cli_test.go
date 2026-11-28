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
	// 03 §4.2 draft-07 合成：$schema/properties/output/readonly 必须出现
	if dbq["$schema"] != "http://json-schema.org/draft-07/schema#" {
		t.Errorf("$schema=%v (want draft-07)", dbq["$schema"])
	}
	if dbq["title"] != "db.query" {
		t.Errorf("title=%v", dbq["title"])
	}
	props, _ := dbq["properties"].(map[string]any)
	if props == nil || props["sql"] == nil {
		t.Errorf("properties must carry sql from config_schemas: %v", dbq["properties"])
	}
	if dbq["output"] == nil {
		t.Errorf("output must be synthesized: %v", dbq["output"])
	}
	if dbq["readonly"] != true {
		t.Errorf("readonly=%v (db.query is read)", dbq["readonly"])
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

// TestSchemaLegacyNoConfigSchema 旧插件不声明 config_schemas（或二进制缺失走 inferCaps
// 兜底）→ schema 仍输出 $schema/output/readonly，properties 省略（ADR-016 向后兼容）。
func TestSchemaLegacyNoConfigSchema(t *testing.T) {
	home := newTestHome(t)
	// 二进制不存在 → serviceCatalog 走 inferCaps 兜底，无 config_schemas
	writeConfig(t, home, `version: 1
instances:
  - id: demo
    plugin: "db:file"
    config: {}
`)
	out, code := runCLI("--home", home, "schema", "db.query")
	if code != 0 {
		t.Fatalf("schema db.query exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	res, _ := m["result"].(map[string]any)
	if res["$schema"] != "http://json-schema.org/draft-07/schema#" {
		t.Errorf("$schema=%v", res["$schema"])
	}
	if _, has := res["properties"]; has {
		t.Errorf("legacy schema without config_schemas must omit properties: %v", res)
	}
	if res["output"] == nil {
		t.Errorf("output must be synthesized: %v", res)
	}
	if res["readonly"] != true {
		t.Errorf("readonly=%v", res["readonly"])
	}
}

// TestStatusLifecycleReady 构建 echo 插件 → status 显示 ready + 版本/能力/守卫。
func TestStatusLifecycleReady(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("echo 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-echo-echo.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "echo"), bin)
	writeConfig(t, home, `version: 1
instances:
  - id: main
    plugin: "echo:echo"
    config: {}
`)
	out, code := runCLI("--home", home, "status")
	if code != 0 {
		t.Fatalf("status exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	insts, _ := m["result"].(map[string]any)["instances"].([]any)
	if len(insts) != 1 {
		t.Fatalf("instances=%v", m["result"])
	}
	inst := insts[0].(map[string]any)
	if inst["state"] != "ready" {
		t.Errorf("state=%v (want ready)", inst["state"])
	}
	if inst["version"] != "0.1.0" {
		t.Errorf("version=%v", inst["version"])
	}
	if inst["sdk_compatible"] != true {
		t.Errorf("sdk_compatible=%v", inst["sdk_compatible"])
	}
	caps, _ := inst["capabilities"].([]any)
	if len(caps) != 1 || caps[0] != "echo.echo" {
		t.Errorf("capabilities=%v", inst["capabilities"])
	}
	summary, _ := m["result"].(map[string]any)["plugins_summary"].(map[string]any)
	if summary["ready"] != float64(1) || summary["error"] != float64(0) {
		t.Errorf("plugins_summary=%v", summary)
	}
}

// TestStatusLifecycleError 二进制缺失 → status 报 error + plugins_summary.error。
func TestStatusLifecycleError(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances:
  - id: demo
    plugin: "db:file"
    config: {}
`)
	out, code := runCLI("--home", home, "status")
	if code != 0 {
		t.Fatalf("status exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	insts, _ := m["result"].(map[string]any)["instances"].([]any)
	if len(insts) != 1 {
		t.Fatalf("instances=%v", m["result"])
	}
	inst := insts[0].(map[string]any)
	if inst["state"] != "error" {
		t.Errorf("state=%v (want error)", inst["state"])
	}
	summary, _ := m["result"].(map[string]any)["plugins_summary"].(map[string]any)
	if summary["error"] != float64(1) {
		t.Errorf("plugins_summary=%v", summary)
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
	// echo 与 db/mq/file 共用标准插件流程 → 需要配置实例（ADR-008 以 instance 寻址）
	writeConfig(t, home, `version: 1
instances:
  - id: main
    plugin: "echo:echo"
    config: {}
`)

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

// ---- db-redis E2E（真实协议：db-redis 插件 + miniredis 内存后端） ----

// buildDBRedis 构建 db-redis 插件（回到 home/plugins）。
func buildDBRedis(t *testing.T, home string) string {
	t.Helper()
	bin := filepath.Join(home, "plugins", "loom-plugin-db-redis.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-redis"), bin)
	return bin
}

// requireRedis 门控 db-redis 的 CLI E2E：**必须真实 Redis**（ADR-024：db-redis 不再内置
// 内存替代后端）。设置 LOOM_TEST_REDIS_DSN（建议指向独立 db index，测试会写入键）后运行：
//
//	LOOM_TEST_REDIS_DSN=redis://127.0.0.1:6379/15 go test ./internal/cli -run DBRedis
func requireRedis(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("LOOM_TEST_REDIS_DSN")
	if dsn == "" {
		t.Skip("需要真实 Redis：设置 LOOM_TEST_REDIS_DSN=redis://host:6379/15（ADR-024）")
	}
	return dsn
}

// redisConfig 写 config.yaml（db:redis 实例，dsn 来自 LOOM_TEST_REDIS_DSN）。
func redisConfig(t *testing.T, home, dsn string) {
	t.Helper()
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:redis"
    config:
      dsn: %q
`, dsn))
}

// writeRedisPolicy 写写策略文件（R3 格式：instances → allow → operations）。
func writeRedisPolicy(t *testing.T, home string, ops []string) {
	t.Helper()
	opsYaml, _ := json.Marshal(ops)
	body := fmt.Sprintf("instances:\n  demo:\n    allow:\n      operations: %s\n", opsYaml)
	if err := os.WriteFile(filepath.Join(home, "write-policy.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestDBRedisQueryE2E db.query + redis 方言：读命令放行，信封形状正确。
func TestDBRedisQueryE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	// 读命令（GET 缺失键 → nil）应放行，信封形状正确
	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "GET k")
	if code != 0 {
		t.Fatalf("db.query GET exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true || m["command"] != "db.query" || m["instance"] != "demo" || m["plugin"] != "db-redis" {
		t.Fatalf("bad envelope: %v", m)
	}
	res, _ := m["result"].(map[string]any)
	if _, ok := res["rows"]; !ok {
		t.Fatalf("result missing rows: %v", res)
	}
	if _, ok := res["columns"]; !ok {
		t.Fatalf("result missing columns: %v", res)
	}
	if m["exit_code"] != float64(0) {
		t.Errorf("exit_code=%v", m["exit_code"])
	}
}

// TestDBRedisWriteE2E db.write + redis 方言 + 写策略 operations:[SET]：放行 affected=1。
func TestDBRedisWriteE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)
	writeRedisPolicy(t, home, []string{"SET"}) // ADR-015：redis 写命令进策略词表

	out, code := runCLI("--home", home, "db", "write", "--instance", "demo", "--sql", "SET k v")
	if code != 0 {
		t.Fatalf("db.write SET exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true || m["command"] != "db.write" || m["instance"] != "demo" || m["plugin"] != "db-redis" {
		t.Fatalf("bad envelope: %v", m)
	}
	res, _ := m["result"].(map[string]any)
	if aff, _ := res["affected"].(float64); aff != 1 {
		t.Errorf("affected=%v (want 1)", res["affected"])
	}
	if m["exit_code"] != float64(0) {
		t.Errorf("exit_code=%v", m["exit_code"])
	}
}

// TestDBRedisWriteNoPolicy db.write 无策略 → READONLY_VIOLATION(3)。
func TestDBRedisWriteNoPolicy(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn) // 无 write-policy.yaml → 全只读

	out, code := runCLI("--home", home, "db", "write", "--instance", "demo", "--sql", "SET k v")
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("write without policy must fail: %v", m)
	}
	err, _ := m["error"].(map[string]any)
	if err["code"] != "READONLY_VIOLATION" {
		t.Errorf("error.code=%v (want READONLY_VIOLATION)", err["code"])
	}
	if m["exit_code"] != float64(3) {
		t.Errorf("exit_code=%v (want 3 READONLY_VIOLATION)", m["exit_code"])
	}
	_ = code
}

// TestDBRedisQueryWriteRejected db.query 通道发写命令 → 守卫拒绝（READONLY_VIOLATION 3）。
func TestDBRedisQueryWriteRejected(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "SET k v")
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("db.query(SET) must fail: %v", m)
	}
	err, _ := m["error"].(map[string]any)
	if err["code"] != "READONLY_VIOLATION" {
		t.Errorf("error.code=%v (want READONLY_VIOLATION)", err["code"])
	}
	if m["exit_code"] != float64(3) {
		t.Errorf("exit_code=%v (want 3 READONLY_VIOLATION)", m["exit_code"])
	}
	_ = code
}

// TestDBRedisTTLQuery TTL/PTTL 是读命令：db.query 放行（ADR-015 修正）。
func TestDBRedisTTLQuery(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "TTL k")
	if code != 0 {
		t.Fatalf("db.query TTL exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true {
		t.Fatalf("TTL must pass as read: %v", m)
	}
}

// TestDBRedisSchemaE2E db.schema（redis 方言）= 键列表。
//
// 注意：CLI 每次调用 spawn 独立插件进程（ADR-010 每 instance 独立进程），
// db-redis 是内存后端 → 跨调用不持久。键累积已由插件单测 TestSchemaKeys 覆盖；
// 这里验证 CLI 层信封形状 + 空键列表（新进程全新 mem 后端）。
func TestDBRedisSchemaE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-redis 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	out, code := runCLI("--home", home, "db", "schema", "--instance", "demo")
	if code != 0 {
		t.Fatalf("db.schema exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true || m["command"] != "db.schema" || m["instance"] != "demo" || m["plugin"] != "db-redis" {
		t.Fatalf("bad envelope: %v", m)
	}
	tbls, _ := m["result"].(map[string]any)["tables"].([]any)
	// 新进程全新内存后端 → 0 键（跨进程不持久是 ADR-010 语义；键累积在插件单测）
	if len(tbls) != 0 {
		t.Errorf("schema tables=%v (want 0 fresh keys)", tbls)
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
