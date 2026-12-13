package cli

import (
	"strings"
	"testing"
)

// ADR-110 D-14：静态分组（plugin / audit / config）遇到不认识的子命令，
// 必须发失败信封 + exit 2；不能只往 stderr 打用法然后 exit 0（stdout 0 字节）。
// 对 agent 来说，那等于"命令成功了，什么都没做"。
func TestStaticGroupUnknownSubcommandEmitsEnvelope(t *testing.T) {
	home := hintHome(t)
	for _, group := range []string{"plugin", "audit", "config"} {
		out, code := runCLI("--home", home, group, "zzz")
		if code != 2 {
			t.Fatalf("%s: want exit 2, got %d: %s", group, code, out)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatalf("%s: 失败路径不得静默无输出", group)
		}
		e := errObj(t, out)
		if e["code"] != "BAD_ARGUMENT" {
			t.Fatalf("%s: code=%v want BAD_ARGUMENT: %s", group, e["code"], out)
		}
		exp, _ := e["expected"].(map[string]any)
		cmds, _ := exp["commands"].([]any)
		if len(cmds) == 0 {
			t.Fatalf("%s: expected.commands 不得为空/缺失: %s", group, out)
		}
		hint, _ := e["hint"].(string)
		if !strings.Contains(hint, "下的子命令") {
			t.Fatalf("%s: hint 应说明子命令不存在: %q", group, hint)
		}
	}
}

// ADR-110 D-11：叶子命令（有位置参数）的解析错误，不能被改写成"未知子命令"。
// `echo -i app hello --bogus` 的真实原因是 --bogus，hello 是 echo 的 message。
func TestLeafPositionalIsNotVerb(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "echo", "-i", "app", "hello", "--bogus")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	msg, _ := e["message"].(string)
	if !strings.Contains(msg, "unknown flag") {
		t.Fatalf("message 应是 flag 错误，而非 unknown command: %q", msg)
	}
	if strings.Contains(msg, "hello") {
		t.Fatalf("位置参数被当成命令名: %q", msg)
	}
	exp, _ := e["expected"].(map[string]any)
	if exp["flag"] == nil && exp["flags"] == nil {
		t.Fatalf("应给出 flag 修正位: %#v", e["expected"])
	}
}

// ADR-110 D-12/D-15：多给的位�置参数必须报错，且要说清"这是多给的位置参数"，
// 不能静默忽略（status zzz 曾返回 ok:true）、也不能说成"命令名拼错"。
func TestExtraPositionalRejected(t *testing.T) {
	home := hintHome(t)
	cases := [][]string{
		{"status", "zzz"},
		{"doctor", "zzz"},
		{"version", "zzz"},
		{"plugin", "list", "extra"},
		{"db", "query", "-i", "app", "--sql", "select 1", "extra"},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c...)...)
		if code != 2 {
			t.Fatalf("%v: want exit 2, got %d: %s", c, code, out)
		}
		e := errObj(t, out)
		msg, _ := e["message"].(string)
		if !strings.Contains(msg, "unexpected argument") {
			t.Fatalf("%v: message 应说明多给了位置参数: %q", c, msg)
		}
		if strings.Contains(msg, "unknown command") {
			t.Fatalf("%v: 不得把多余位置参数说成未知子命令: %q", c, msg)
		}
	}
}

// ADR-110 D-16：未知能力名是调用方写错（BAD_ARGUMENT/2 + 候选清单），
// 不是"服务不可用"（那是插件缺/实例缺，处置动作不同）。
func TestSchemaUnknownCapabilityIsBadArgument(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "schema", "zzz")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	if e["code"] != "BAD_ARGUMENT" {
		t.Fatalf("code=%v want BAD_ARGUMENT: %s", e["code"], out)
	}
	exp, _ := e["expected"].(map[string]any)
	if cmds, _ := exp["commands"].([]any); len(cmds) == 0 {
		t.Fatalf("应列出可用能力: %s", out)
	}
}

// ADR-110 D-13：同一根因（子命令名不存在）只有一套文案，动态分组与静态分组一致。
func TestVerbHintWordingUnified(t *testing.T) {
	home := hintHome(t)
	cases := [][]string{
		{"db", "qery", "-i", "app"},
		{"db", "qery", "--max-rows", "3"},
		{"plugin", "zzz"},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c...)...)
		if code != 2 {
			t.Fatalf("%v: want exit 2, got %d: %s", c, code, out)
		}
		hint, _ := errObj(t, out)["hint"].(string)
		if !strings.Contains(hint, "下的子命令") {
			t.Fatalf("%v: hint 文案未统一: %q", c, hint)
		}
		if strings.Contains(hint, "下的能力") {
			t.Fatalf("%v: 仍在用第二套文案: %q", c, hint)
		}
	}
}
