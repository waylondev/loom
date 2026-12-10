package cli

import (
	"strings"
	"testing"
)

// 钉住 ADR-096：能力名写错时的建议只走两条**纯结构**规则（编辑距离最近、唯一前缀），
// 宿主不维护别名表。这里用 `file` 的兜底命令（插件缺失也会进树，见 misuse_test.go）。

func TestUnknownCommandSuggestsNearest(t *testing.T) {
	home := misuseHome(t)

	out, code := runCLI("--home", home, "file", "listt")
	if code != 2 {
		t.Fatalf("exit=%d want 2", code)
	}
	errObj, _ := parseEnv(t, out)["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("缺少 error: %s", out)
	}
	hint, _ := errObj["hint"].(string)
	if !strings.Contains(hint, "list") {
		t.Errorf("编辑距离应把 listt 指向 list: %q", hint)
	}
	exp, _ := errObj["expected"].(map[string]any)
	if exp == nil || exp["command"] != "list" {
		t.Errorf("expected.command 应为 list: %v", errObj["expected"])
	}
}

func TestUnknownCommandUniquePrefix(t *testing.T) {
	home := misuseHome(t)

	out, code := runCLI("--home", home, "file", "op")
	if code != 2 {
		t.Fatalf("exit=%d want 2", code)
	}
	errObj, _ := parseEnv(t, out)["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("缺少 error: %s", out)
	}
	hint, _ := errObj["hint"].(string)
	if !strings.Contains(hint, "open") {
		t.Errorf("唯一前缀应把 op 指向 open: %q", hint)
	}
}

// ADR-096 的另一半：不猜。同义词（exec → write）不在结构规则能覆盖的范围内，
// 这时只给全量清单，不给"你是不是指 write"。
func TestUnknownCommandNoAliasGuess(t *testing.T) {
	home := misuseHome(t)

	out, code := runCLI("--home", home, "file", "exec")
	if code != 2 {
		t.Fatalf("exit=%d want 2", code)
	}
	errObj, _ := parseEnv(t, out)["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("缺少 error: %s", out)
	}
	if exp, ok := errObj["expected"].(map[string]any); ok {
		if _, has := exp["command"]; has {
			t.Errorf("同义词不该被猜成具体命令: %v", exp)
		}
		if _, has := exp["commands"]; !has {
			t.Errorf("应回落为全量清单: %v", exp)
		}
	}
}
