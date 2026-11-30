package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestPluginCheckBadArgs 覆盖 check 的两条"跑不起来"路径：
// 缺 plugin.yaml / 缺已构建的二进制，都必须是 BAD_ARGUMENT(2) 信封，
// 而不是笼统的 GENERIC——作者需要区分"我目录给错了"与"环境坏了"。
func TestPluginCheckBadArgs(t *testing.T) {
	dir := t.TempDir()
	out, code := runCLI("plugin", "check", "--dir", dir)
	if code != 2 {
		t.Fatalf("缺 plugin.yaml 时退出码 = %d，want 2（stdout=%s）", code, out)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("信封不是 JSON: %v (%s)", err, out)
	}
	if env["ok"] != false {
		t.Fatalf("ok = %v，want false", env["ok"])
	}
	errObj, _ := env["error"].(map[string]any)
	if errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("error.code = %v，want BAD_ARGUMENT", errObj["code"])
	}

	// 有 plugin.yaml、但二进制没构建：同一错误码，消息里点明缺哪个文件。
	if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(
		"apiVersion: loom/v1\nkind: echo\ndriver: echo\nbinary: loom-plugin-echo\nversion: 0.1.0\nsdkVersion: 0.1.0\ncapabilities:\n  - echo.echo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code = runCLI("plugin", "check", "--dir", dir)
	if code != 2 {
		t.Fatalf("缺二进制时退出码 = %d，want 2（stdout=%s）", code, out)
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("信封不是 JSON: %v (%s)", err, out)
	}
	if msg, _ := env["error"].(map[string]any)["message"].(string); msg == "" {
		t.Fatal("error.message 为空，应指明缺失的二进制路径")
	}
}
