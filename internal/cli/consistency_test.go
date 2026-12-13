package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/sdk/types"
)

// ADR-111 R-4：配置不可解析时，读配置的命令统一 CONFIG_INVALID；
// config show 此前报 BAD_ARGUMENT，与 status/db 的口径不一致。
func TestConfigShowParseErrorIsConfigInvalid(t *testing.T) {
	home := hintHome(t)
	bad := filepath.Join(home, "broken.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\ninstances: {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("--home", home, "--config", bad, "config", "show")
	if code != 2 {
		t.Fatalf("want exit 2, got %d: %s", code, out)
	}
	e := errObj(t, out)
	if e["code"] != "CONFIG_INVALID" {
		t.Fatalf("code=%v want CONFIG_INVALID: %s", e["code"], out)
	}
}

// 不读配置的命令不能"假装环境没问题"：plugin list 正常输出，但必须带 warning。
func TestPluginListWarnsOnBrokenConfig(t *testing.T) {
	home := hintHome(t)
	bad := filepath.Join(home, "broken2.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\ninstances: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("--home", home, "--config", bad, "plugin", "list")
	if code != 0 {
		t.Fatalf("plugin list 本身不依赖配置，应正常输出: exit=%d %s", code, out)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
		t.Fatalf("信封不是合法 JSON: %v", err)
	}
	ws, _ := env["warnings"].([]any)
	found := false
	for _, w := range ws {
		if s, _ := w.(string); strings.Contains(s, "config not parseable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("坏配置必须出现在 warnings 里: %s", out)
	}
}

// ADR-111 R-5：TIMEOUT 信封带生效超时值，且不改动 message 原文。
func TestTimeoutCarriesEffectiveTimeout(t *testing.T) {
	base := envelope.FailOn("db.query", "pg", "db-postgres", "TIMEOUT",
		"rpc call Invoke cancelled (soft cancel honoured)", 1000)
	got := attachTimeoutFact(base, 500*time.Millisecond)
	if got.Error.Message != base.Error.Message {
		t.Fatalf("message 必须保持原文: %q", got.Error.Message)
	}
	exp, _ := got.Error.Expected.(map[string]any)
	if exp["timeout"] != "500ms" {
		t.Fatalf("expected.timeout=%v want 500ms", got.Error.Expected)
	}
	if !strings.Contains(got.Error.Hint, "500ms") {
		t.Fatalf("hint 应写明生效超时: %q", got.Error.Hint)
	}
}

// 非 TIMEOUT 的失败不得被塞超时事实（避免"每个错误都带一句超时"）。
func TestTimeoutFactOnlyForTimeout(t *testing.T) {
	base := envelope.FailOn("db.query", "pg", "db-postgres", "GENERIC", "no such table", 10)
	if got := attachTimeoutFact(base, time.Second); got.Error.Hint != "" {
		t.Fatalf("GENERIC 不该带超时 hint: %q", got.Error.Hint)
	}
	// 已声明 code 常量的等值检查（防止拼写漂移）
	if string(types.ErrTimeout) != "TIMEOUT" {
		t.Fatalf("ErrTimeout=%q", types.ErrTimeout)
	}
}
