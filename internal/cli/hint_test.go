package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 03 §3.2：error 的机器可读修正位（hint / expected）。
//
// 这组断言锁的是**给 agent 的可执行性**：失败信封必须能让调用方一次改对下一次
// 调用（哪个 flag、哪个实例、哪个能力），而不是逼它读自然语言、或再跑一遍 schema。
// 同时锁反向口径：给不出可执行修正的场景**不得**凭空造 hint（否则等于噪音）。

func errObj(t *testing.T, out string) map[string]any {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
		t.Fatalf("信封不是合法 JSON: %v\n%s", err, out)
	}
	e, _ := env["error"].(map[string]any)
	if e == nil {
		t.Fatalf("失败信封缺 error 对象: %s", out)
	}
	return e
}

// hintHome 造一台带 db 实例的宿主（db:file + 已安装插件 + 临时 DSN），
// 这样 `db` 命令树才存在（命令树由配置里的实例 + 插件目录共同决定）。
func hintHome(t *testing.T) string {
	t.Helper()
	home := newTestHome(t)
	installPlugin(t, home, "db-file")
	dsn := strings.ReplaceAll(filepath.Join(home, "hint.db"), `\`, `/`)
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: app
    plugin: "db:file"
    config:
      dsn: '%s'
  - id: beta
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn, dsn))
	return home
}

// 下划线 ↔ 连字符是 agent 最常犯的 flag 手误，必须命中最接近的合法 flag。
func TestHintUnknownFlagSuggestsNearest(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "db", "query", "--instance", "app", "--max_rows", "5", "--sql", "select 1")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	if e["code"] != "BAD_ARGUMENT" {
		t.Fatalf("code=%v want BAD_ARGUMENT", e["code"])
	}
	hint, _ := e["hint"].(string)
	if !strings.Contains(hint, "--max-rows") {
		t.Fatalf("hint 未指向 --max-rows: %q", hint)
	}
	exp, _ := e["expected"].(map[string]any)
	if exp == nil || exp["flag"] != "--max-rows" || exp["given"] != "--max_rows" {
		t.Fatalf("expected 结构不对: %#v", e["expected"])
	}
}

// 实例拼错要给清单 + 最近项：agent 改一次就能跑对。
func TestHintUnknownInstanceListsInstances(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "db", "query", "--instance", "ape", "--sql", "select 1")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	if e["code"] != "UNKNOWN_INSTANCE" {
		t.Fatalf("code=%v want UNKNOWN_INSTANCE", e["code"])
	}
	exp, _ := e["expected"].(map[string]any)
	ids, _ := exp["instances"].([]any)
	if len(ids) != 2 {
		t.Fatalf("expected.instances 应列全部实例: %#v", exp)
	}
	if exp["instance"] != "app" {
		t.Fatalf("就近匹配应为 app: %#v", exp)
	}
}

// 能力名拼错要给候选能力清单。
func TestHintUnknownCapabilityListsCommands(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "db", "qery", "--instance", "app")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	exp, _ := e["expected"].(map[string]any)
	cmds, _ := exp["commands"].([]any)
	if len(cmds) == 0 {
		t.Fatalf("expected.commands 为空: %#v", exp)
	}
	for _, want := range []string{"query", "schema", "write"} {
		found := false
		for _, c := range cmds {
			if c == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected.commands 缺 %s: %#v", want, cmds)
		}
	}
}

// 回归 D-09：带 -i <实例> 的解析期报错，不能把实例名当成"多余的子命令"。
// 早些时候未知 flag 的识别只跳 `--flag value`，`-i app` 的 app 会被当成动词。
func TestInstanceValueNotTreatedAsVerb(t *testing.T) {
	home := hintHome(t)
	cases := [][]string{
		{"db", "query", "-i", "app", "--sql", "select 1", "--output", "yaml"},
		{"db", "query", "-i", "app", "--nope", "1"},
		{"db", "query", "--sql", "select 1", "--output", "yaml", "-i", "app"},
		{"db", "query", "-i", "app", "--sql", "select 1", "--max-rows", "abc"},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home}, c...)...)
		if code != 2 {
			t.Fatalf("%v: want exit 2, got %d: %s", c, code, out)
		}
		e := errObj(t, out)
		exp, hasExp := e["expected"].(map[string]any)
		if hasExp && exp["given"] == "app" {
			t.Fatalf("%v: 实例名 app 被当成动词: %s", c, out)
		}
		hint, _ := e["hint"].(string)
		if strings.Contains(hint, "app 不是") || strings.Contains(hint, "不是 db.query 下的子命令") {
			t.Fatalf("%v: 附带了针对实例名的假 hint: %s", c, out)
		}
	}
}

// D-10：动词拼错时 message 必须与 hint 同源（只读 message 的调用方也拿到根因）。
func TestVerbMessageMatchesHint(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "db", "qery", "--max-rows", "3")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	msg, _ := e["message"].(string)
	if !strings.Contains(msg, "qery") || strings.Contains(msg, "unknown flag") {
		t.Fatalf("message 应与 hint 同源（动词根因）: %q", msg)
	}
}

// 反向口径：给不出可执行修正时不得有 hint 键（保持"按需出现"的语义）。
func TestNoHintWhenNoActionableFix(t *testing.T) {
	home := hintHome(t)
	out, _ := runCLI("--home", home, "version", "--output", "yaml")
	e := errObj(t, out)
	if _, ok := e["hint"]; ok {
		t.Fatalf("想不出修正就不该有 hint: %s", out)
	}
	if _, ok := e["expected"]; ok {
		t.Fatalf("想不出修正就不该有 expected: %s", out)
	}
}

// 动词拼错 + 子命令的 flag：cobra 先炸 unknown flag，但根因是能力名不存在。
// 修正位必须指向能力名（否则 agent 会去换 flag，越改越远，ADR-108）。
func TestHintUnknownVerbWinsOverUnknownFlag(t *testing.T) {
	home := hintHome(t)
	out, code := runCLI("--home", home, "db", "qery", "--max-rows", "3", "--instance", "app")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	hint, _ := e["hint"].(string)
	if !strings.Contains(hint, "qery") || !strings.Contains(hint, "query") {
		t.Fatalf("hint 应指向能力名 query: %q", hint)
	}
	exp, _ := e["expected"].(map[string]any)
	if exp["command"] != "query" || exp["given"] != "qery" {
		t.Fatalf("expected 应带能力名修正位: %#v", e["expected"])
	}
}

// 配置解析失败时命令树为空，任何能力名都"不存在"：此时补"子命令拼错"
// 等于把根因降级成手误，必须保持无 hint（ADR-108）。
func TestNoVerbHintWhenConfigBroken(t *testing.T) {
	home := hintHome(t)
	bad := filepath.Join(home, "bad.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\ninstances: {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("--home", home, "--config", bad, "db", "qery")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	if e["code"] != "CONFIG_INVALID" {
		t.Fatalf("code=%v want CONFIG_INVALID: %s", e["code"], out)
	}
	if _, ok := e["hint"]; ok {
		t.Fatalf("配置坏掉时不该补子命令 hint: %s", out)
	}
}

// stderr 不得复述错误：成功与失败路径都只留信封（配合 §3 的"脏 stderr"口径）。
func TestFailureKeepsStderrClean(t *testing.T) {
	home := hintHome(t)
	_, code, errOut := runCLI3("--home", home, "db", "query", "--instance", "app", "--max_rows", "5")
	if code != 2 {
		t.Fatalf("want exit 2, got %d", code)
	}
	if strings.TrimSpace(errOut) != "" {
		t.Fatalf("参数错误路径仍向 stderr 写入了 %q", errOut)
	}
}

// runCLI3 与 runCLI 同构，额外捕获 stderr（信封走 stdout，人类信息走 stderr）。
func runCLI3(args ...string) (string, int, string) {
	var outBuf, errBuf bytes.Buffer
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(&outBuf, rOut); done <- struct{}{} }()
	go func() { _, _ = io.Copy(&errBuf, rErr); done <- struct{}{} }()
	code := Run(args)
	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	<-done
	<-done
	_ = rOut.Close()
	_ = rErr.Close()
	return outBuf.String(), code, errBuf.String()
}
