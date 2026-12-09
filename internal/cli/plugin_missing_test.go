package cli

import (
	"strings"
	"testing"
)

// 插件缺失/损坏时命令树缺节点，cobra 只能报 `unknown command "http"`。修复前宿主把它
// 当成 BAD_ARGUMENT(exit 2)——agent 会去改调用名，而正确动作是装/修插件。
// 修复后必须报 PLUGIN_UNAVAILABLE(exit 4)，并带可执行的 hint + expected。
func TestMissingPluginIsPluginUnavailable(t *testing.T) {
	home := newTestHome(t) // plugins 目录为空，即"驱动没装"
	writeConfig(t, home, `version: 1
instances:
  hb:
    plugin: http:raw
    config:
      base_url: https://example.com
`)
	out, code, errOut := runCLI3("http", "get", "--instance", "hb", "--path", "/x", "--home", home)
	if code != 4 {
		t.Fatalf("exit=%d want 4（退出码常量 ExitPluginUnavailable）| %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("失败信封缺 error 段: %s", out)
	}
	if got := errObj["code"]; got != "PLUGIN_UNAVAILABLE" {
		t.Fatalf("error.code=%v want PLUGIN_UNAVAILABLE | %s", got, out)
	}
	// 根因必须点明"驱动没有可用插件"，而不是"命令不存在"。
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "http:raw") {
		t.Fatalf("message 未点明缺的驱动: %q", msg)
	}
	if strings.Contains(msg, "unknown command") {
		t.Fatalf("根因被误报成未知命令: %q", msg)
	}
	if hint, _ := errObj["hint"].(string); hint == "" {
		t.Fatalf("缺 hint（agent 拿不到修复动作）: %s", out)
	}
	exp, _ := errObj["expected"].(map[string]any)
	if exp == nil || exp["kind"] != "http" {
		t.Fatalf("expected.kind 缺失或不对: %#v | %s", exp, out)
	}
	if got, _ := env["exit_code"].(float64); int(got) != code {
		t.Fatalf("信封 exit_code=%v != 进程 %d（03 §2.3 恒等）", got, code)
	}
	// stderr 必须干净：失败信封走 stdout，不往 stderr 撒内部话。
	if strings.TrimSpace(errOut) != "" {
		t.Fatalf("stderr 非空: %q", errOut)
	}
}

// 与上面互斥：名字确实打错（不是任何已声明 kind）时仍是 BAD_ARGUMENT(exit 2)。
func TestUnknownKindStillBadArgument(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")
	out, code := runCLI("nosuchkind", "--home", home)
	if code != 2 {
		t.Fatalf("exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("拼错命令应报 BAD_ARGUMENT: %s", out)
	}
}

// 宿主兜底（ADR-020 L2）生成的能力没有来源插件，但 schema 里 plugin 字段不能缺：
// 缺字段会被 agent 读成"不需要插件"，与事实相反。
func TestSchemaBuiltinFallbackHasPluginField(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")
	out, code := runCLI("schema", "--home", home)
	if code != 0 {
		t.Fatalf("schema exit=%d | %s", code, out)
	}
	env := parseEnv(t, out)
	res, _ := env["result"].(map[string]any)
	services, _ := res["services"].(map[string]any)
	if len(services) == 0 {
		t.Fatalf("services 为空: %s", out)
	}
	for name, raw := range services {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		p, _ := m["plugin"].(string)
		if p == "" {
			t.Fatalf("%s 缺 plugin 字段（agent 无从判断要装哪个插件）", name)
		}
		if strings.HasSuffix(p, ":builtin") {
			if b, _ := m["builtin"].(bool); !b {
				t.Fatalf("%s 标了 builtin 驱动但 builtin=false", name)
			}
		}
	}
	// 具体钉一条：插件目录为空时 file.list 来自兜底表。
	if m, ok := services["file.list"].(map[string]any); ok {
		if p, _ := m["plugin"].(string); p != "file:builtin" {
			t.Fatalf("file.list plugin=%v want file:builtin", p)
		}
	}
}
