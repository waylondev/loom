package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 09 §7 #13：配置不可解析时，命令树为空 → 任何能力命令都会被 cobra 判成
// `unknown command`。修复前这条路径报 BAD_ARGUMENT，与"命令真的不存在"
// 无法区分；修复后必须报 CONFIG_INVALID（exit 仍为 2）。

// brokenConfig 是真实故障形状：`version: 1` / `instances:` 被写了两遍
// （重复顶层键），YAML 解码器拒绝。
const brokenConfig = `version: 1
instances:
  app:
    plugin: echo
version: 1
instances:
  bad:
    plugin: echo
`

func TestConfigInvalidNotUnknownCommand(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, brokenConfig)

	out, code := runCLI("db", "query", "--instance", "app", "--sql", "select 1", "--home", home)
	if code != 2 {
		t.Fatalf("exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("失败信封缺 error 段: %s", out)
	}
	if got := errObj["code"]; got != "CONFIG_INVALID" {
		t.Fatalf("error.code=%v want CONFIG_INVALID | %s", got, out)
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "配置文件无法解析") {
		t.Fatalf("message 未点明配置根因: %q", msg)
	}
	// 回归点：修复前这里会是 `unknown command "echo" for "loom"`。
	if strings.Contains(msg, "unknown command") {
		t.Fatalf("配置根因被误报成未知命令: %q", msg)
	}
	if got, _ := env["exit_code"].(float64); int(got) != code {
		t.Fatalf("信封 exit_code=%v != 进程 %d（03 §2.3 恒等）", got, code)
	}
}

// 元命令不依赖命令树：配置坏了也必须照常工作（否则用户没法自诊断）。
func TestConfigInvalidMetaCommandsStillWork(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, brokenConfig)

	out, code := runCLI("version", "--home", home)
	if code != 0 {
		t.Fatalf("version 在配置损坏时也应 exit 0，得到 %d | %s", code, out)
	}

	out, code = runCLI("schema", "--home", home)
	if code != 2 {
		t.Fatalf("schema exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "CONFIG_INVALID" {
		t.Fatalf("schema 应报 CONFIG_INVALID: %s", out)
	}
}

// 配置正常时，拼错的命令名仍是 BAD_ARGUMENT（不能把两件事合并成 CONFIG_INVALID）。
func TestUnknownCommandStillBadArgument(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")

	out, code := runCLI("db", "qery", "--home", home)
	if code != 2 {
		t.Fatalf("exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("拼错命令应报 BAD_ARGUMENT: %s", out)
	}
}

// --config 显式指向坏文件时同样归因（envFromArgs 走的是同一路径）。
func TestConfigInvalidViaExplicitConfigFlag(t *testing.T) {
	home := newTestHome(t)
	bad := filepath.Join(home, "bad.yaml")
	if err := os.WriteFile(bad, []byte(brokenConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("db", "query", "--instance", "app", "--sql", "select 1", "--home", home, "--config", bad)
	if code != 2 {
		t.Fatalf("exit=%d want 2 | %s", code, out)
	}
	env := parseEnv(t, out)
	errObj, _ := env["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "CONFIG_INVALID" {
		t.Fatalf("--config 坏文件应报 CONFIG_INVALID: %s", out)
	}
}
