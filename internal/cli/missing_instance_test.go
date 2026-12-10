package cli

import (
	"strings"
	"testing"
)

// file.* 的命令面来自内置兜底声明（builtinFallbacks），插件没装也没有实例时，
// 旧行为只报「--instance 必须指定」——agent 会继续补 --instance，永远补不出来。
// ADR-091：这种状态必须报 PLUGIN_UNAVAILABLE(4) 并指向「装插件 + 声明实例」。
func TestNoInstanceWithBuiltinFallbackIsPluginUnavailable(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")
	out, code, errOut := runCLI3("file", "open", "--path", "a.txt", "--home", home)
	if code != 4 {
		t.Fatalf("exit=%d want 4 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("缺 error 段: %s", out)
	}
	if errObj["code"] != "PLUGIN_UNAVAILABLE" {
		t.Fatalf("code=%v want PLUGIN_UNAVAILABLE", errObj["code"])
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "file") || strings.Contains(msg, "必须指定") {
		t.Fatalf("message 没把根因说成「没有驱动」: %q", msg)
	}
	hint, _ := errObj["hint"].(string)
	if !strings.Contains(hint, "plugin") && !strings.Contains(hint, "插件") {
		t.Fatalf("hint 未指向装插件: %q", hint)
	}
	exp, _ := errObj["expected"].(map[string]any)
	if exp == nil || exp["kind"] != "file" {
		t.Fatalf("expected.kind 缺失: %#v", exp)
	}
	if got, _ := env["exit_code"].(float64); int(got) != code {
		t.Fatalf("信封 exit_code=%v != 进程 %d", got, code)
	}
	if strings.TrimSpace(errOut) != "" {
		t.Fatalf("stderr 非空: %q", errOut)
	}
}

// 该 kind 确实配置了实例、只是调用时漏了 --instance：仍是 BAD_ARGUMENT(2)，
// 但 expected 里必须带实例清单（拼错名字一眼可改）。
func TestMissingInstanceListsInstancesOfKind(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances:
  fs1:
    plugin: file:sftp
    config:
      host: example.com
`)
	out, code := runCLI("file", "list", "--home", home)
	if code != 2 {
		t.Fatalf("exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("应报 BAD_ARGUMENT: %s", out)
	}
	exp, _ := errObj["expected"].(map[string]any)
	list, _ := exp["instances"].([]any)
	if len(list) != 1 || list[0] != "fs1" {
		t.Fatalf("expected.instances=%#v want [fs1]", exp["instances"])
	}
}
