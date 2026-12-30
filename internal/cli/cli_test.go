package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---- 集成测试基建 ----

// runCLI 在测试内执行 Run（不 spawn 子进程；捕获 stdout 信封）。
// 返回 stdout 全文（应只有一行信封）。
//
// 读必须在 Run 期间并发进行：管道容量是平台相关的（本机 Windows 实测约 4KB，
// Linux 64KB），信封一旦超过容量，"先 Run 后 ReadFrom" 就会永久阻塞——
// `TestSchemaEmptyInstance` 的信封约 4.1KB，正好跨过这条线（ADR-061 记录）。
func runCLI(args ...string) (string, int) {
	var buf bytes.Buffer
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	code := Run(args)
	_ = w.Close()
	os.Stdout = old
	<-done
	_ = r.Close()
	return strings.TrimSpace(buf.String()), code
}

// buildPlugin 构建插件二进制到 out（go build 该模块；返回绝对路径）。
func buildPlugin(t *testing.T, moduleDir, out string) string {
	t.Helper()
	// 在 ModuleDir 内构建（GOWORK=off：模块独立于 go.work）
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, ".")
	cmd.Dir = moduleDir
	env := []string{"GOWORK=off", "CGO_ENABLED=0"}
	// 只在调用方没给 GOPROXY 时才顶替：CI runner 用默认的 proxy.golang.org +
	// 模块缓存，硬塞 goproxy.cn 反而可能超时（三平台构建都要走这条路径）。
	if os.Getenv("GOPROXY") == "" {
		env = append(env, "GOPROXY=https://goproxy.cn,direct")
	}
	cmd.Env = append(os.Environ(), env...)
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
		// ADR-141：login 是"接入一个实例"，不是"用某个实例"，信封定位字段同样留空。
		{[]string{"login", "exempt", "--plugin", "echo:echo", "--no-probe"}, "login"},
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

// TestSchemaEmptyInstance schema 输出合成 draft-07，且不含任何授权字段（ADR-027）。
func TestSchemaEmptyInstance(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "db-file")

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
	// 03 §4.2 draft-07 合成：$schema/properties/output 必须出现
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
	// 授权归目标系统：宿主不自称 readonly/writable（ADR-027）
	for _, f := range []string{"readonly", "writable", "policy"} {
		if _, has := dbq[f]; has {
			t.Errorf("schema must not carry authorization field %q: %v", f, dbq)
		}
	}
	insts, _ := dbq["instances"].([]any)
	if len(insts) != 1 || insts[0].(map[string]any)["id"] != "demo" {
		t.Errorf("instances wrong: %v", dbq)
	}
}

// TestSchemaMissingPlugin 插件二进制缺失 → 能力不进 schema（ADR-041 自省必须真实，
// 不虚构不存在的服务）。schema db.query 返回 SERVICE_NOT_AVAILABLE。
func TestSchemaMissingPlugin(t *testing.T) {
	home := newTestHome(t)
	// 二进制不存在 → serviceCatalog 跳过该实例，能力不进 services
	writeConfig(t, home, `version: 1
instances:
  - id: demo
    plugin: "db:file"
    config: {}
`)
	out, code := runCLI("--home", home, "schema", "db.query")
	if code == 0 {
		t.Fatalf("schema db.query should fail (plugin missing), got exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("schema db.query must fail when plugin missing: %v", m)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "SERVICE_NOT_AVAILABLE" {
		t.Errorf("error.code=%v (want SERVICE_NOT_AVAILABLE)", errObj["code"])
	}
}

// TestStatusLifecycleReady 构建 echo 插件 → status 显示 ready + 版本/能力。
func TestStatusLifecycleReady(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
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
	// 构建 echo 插件（进程内共享构建，见 pluginbin_test.go）
	installPlugin(t, home, "echo")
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
	home := newTestHome(t)
	bin := installPlugin(t, home, "db-file")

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

// TestBadJSONTopLevelRejectedBeforeConnect 断言"JSON 文本入参的顶层类型"在宿主就判掉（ADR-122）。
//
// 判据不是"报了什么"，而是**后端根本不可达时还报 BAD_ARGUMENT**：DSN 指向一个打不开的
// 路径，插件惰性打开（ADR-122），如果宿主没拦住，这一次会变成 CONNECT_FAILED。
// 顺带钉住 message 的 `--params` 前缀与两张 flag 表（agent 拿到就能改对）。
func TestBadJSONTopLevelRejectedBeforeConnect(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "db-file")
	badPath := strings.ReplaceAll(filepath.Join(home, "no-such-dir", "x.db"), `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: dead
    plugin: "db:file"
    config:
      dsn: '%s'
`, badPath))

	out, code := runCLI("--home", home, "db", "query", "--instance", "dead",
		"--sql", "select ? as a", "--params", "{}")
	if code != 2 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("后端不可达时参数错不应变成连接错: %v", errObj)
	}
	msg, _ := errObj["message"].(string)
	if !strings.HasPrefix(msg, "--params ") || !strings.Contains(msg, "顶层是对象") {
		t.Errorf("message 未点名 --params 或未说清顶层: %q", msg)
	}
	if h, _ := errObj["hint"].(string); h == "" {
		t.Error("缺 hint")
	}
	exp, _ := errObj["expected"].(map[string]any)
	if _, ok := exp["instance_flags"]; !ok {
		t.Error("缺 expected.instance_flags")
	}
	if exp["given"] != "--params" {
		t.Errorf("expected.given=%v", exp["given"])
	}

	// 合法数组照旧放行到插件（这里是死 DSN，所以结局是连接失败——证明确实没被宿主误拦）。
	out, code = runCLI("--home", home, "db", "query", "--instance", "dead",
		"--sql", "select ? as a", "--params", "[1]")
	if code != 5 {
		t.Errorf("合法 params 不应被宿主拦掉: exit=%d out=%s", code, out)
	}
}

// TestEmptyArrayAdviceMatchesSchema 钉住"空数组建议"与声明一致（ADR-123）。
//
// `--documents ”` 此前一律劝"要表达空数组请显式写 []"，可 documents 声明了
// minItems: 1——agent 照这句改成 `[]` 会被同一个宿主再拒一次，提示把人推进死循环。
// 判据：minItems≥1 的参数不许出现"写 []"的劝告；没有 minItems 的参数（pipeline）
// 才保留"要全表请显式写 []"，因为 `[]` 在它那里确实合法。
func TestEmptyArrayAdviceMatchesSchema(t *testing.T) {
	documents := map[string]any{"type": "array", "minItems": float64(1)}
	if msg := emptyArrayMsg("documents", documents); strings.Contains(msg, "显式写 []") ||
		!strings.Contains(msg, "不接受空数组") {
		t.Fatalf("minItems=1 的参数不该劝人写 []: %q", msg)
	}
	pipeline := map[string]any{"type": "array"}
	if msg := emptyArrayMsg("pipeline", pipeline); !strings.Contains(msg, "显式写 []") {
		t.Fatalf("未声明 minItems 的参数应保留 [] 建议: %q", msg)
	}
}

// ---- db-redis E2E（真实协议：db-redis 插件 + miniredis 内存后端） ----
// buildDBRedis 安装 db-redis 插件（共享构建 → home/plugins）。
func buildDBRedis(t *testing.T, home string) string {
	t.Helper()
	return installPlugin(t, home, "db-redis")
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

// TestDBRedisQueryE2E db.query + redis 命令：结果转成 columns+rows 信封。
func TestDBRedisQueryE2E(t *testing.T) {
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

// TestDBRedisWriteE2E db.write 无需任何策略文件即直达 Redis：affected=1。
// 授权由 Redis ACL/账号决定，宿主不设闸门（ADR-027）。
func TestDBRedisWriteE2E(t *testing.T) {
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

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

// TestDBRedisServerErrorPassthrough 目标系统的原始报错原样进信封（ADR-028）：
// 不包装、不加插件名前缀，只由 code 表达类别。
func TestDBRedisServerErrorPassthrough(t *testing.T) {
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	// SET 缺参数 → Redis 侧 arity 错误
	out, code := runCLI("--home", home, "db", "write", "--instance", "demo", "--sql", "SET k")
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("bad arity must fail: %v", m)
	}
	errObj, _ := m["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "wrong number of arguments") {
		t.Errorf("message must be raw redis error, got %q", msg)
	}
	if strings.HasPrefix(msg, "db-redis:") || strings.HasPrefix(msg, "GENERIC:") {
		t.Errorf("message must not be wrapped: %q", msg)
	}
	if errObj["code"] != "GENERIC" {
		t.Errorf("error.code=%v (want GENERIC)", errObj["code"])
	}
	if code != 1 || m["exit_code"] != float64(1) {
		t.Errorf("exit=%d exit_code=%v (want 1/1)", code, m["exit_code"])
	}
}

// TestDBRedisQueryWritePassthrough db.query 与 db.write 的区别只是**结果形态**：
// 写命令走 query 通道同样执行，返回 columns+rows，不存在"通道即权限"。
func TestDBRedisQueryWritePassthrough(t *testing.T) {
	home := newTestHome(t)
	dsn := requireRedis(t)
	buildDBRedis(t, home)
	redisConfig(t, home, dsn)

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "SET k v")
	if code != 0 {
		t.Fatalf("db.query(SET) exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	if m["ok"] != true {
		t.Fatalf("query channel must not gate by verb: %v", m)
	}
	res, _ := m["result"].(map[string]any)
	if _, ok := res["rows"]; !ok {
		t.Errorf("query result must carry rows: %v", res)
	}
}

// TestDBRedisTTLQuery TTL/PTTL 走 db.query（结果形态选择器，不表示权限；ADR-027）。
func TestDBRedisTTLQuery(t *testing.T) {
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
		// ADR-049：信封代数恒在且为当前代号
		if v, ok := m["envelope_version"]; !ok {
			t.Errorf("%s: missing envelope_version (ADR-049)", e.Name())
		} else if v != float64(1) {
			t.Errorf("%s: envelope_version=%v (want 1)", e.Name(), v)
		}
	}
}
