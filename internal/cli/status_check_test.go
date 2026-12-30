package cli

import (
	"os"
	"strings"
	"testing"
)

// statusInstances 取 status 结果里的 instances 数组。
func statusInstances(t *testing.T, out string) []map[string]any {
	t.Helper()
	res := loginResultOf(t, out)
	raw, ok := res["instances"].([]any)
	if !ok {
		t.Fatalf("instances 不是数组: %v", res["instances"])
	}
	out2 := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("instances 元素不是对象: %v", it)
		}
		out2 = append(out2, m)
	}
	return out2
}

// 裸 status 是纯静态自省：没有 check 字段、没有 check_summary（ADR-049：不为自省启动进程）。
func TestStatusStaticHasNoCheck(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	if out, code := runCLIStdin("", "--home", home, "login", "probe", "--plugin", "echo:echo"); code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	out, code := runCLIStdin("", "--home", home, "status")
	if code != 0 {
		t.Fatalf("status 失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)
	if _, has := res["check_summary"]; has {
		t.Errorf("没加 --check 不该有 check_summary: %v", res["check_summary"])
	}
	for _, it := range statusInstances(t, out) {
		if _, has := it["check"]; has {
			t.Errorf("没加 --check 不该有 check 字段: %v", it)
		}
	}
}

// --check 真的连一次：通的实例 check.ok=true，且汇总对上。
func TestStatusCheckConnectsHealthyInstance(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	if out, code := runCLIStdin("", "--home", home, "login", "probe", "--plugin", "echo:echo"); code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	out, code := runCLIStdin("", "--home", home, "status", "--check")
	if code != 0 {
		// 连不上是数据不是命令失败：status 本身必须成功
		t.Fatalf("status --check 不该失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)
	sum, ok := res["check_summary"].(map[string]any)
	if !ok || sum["checked"] != float64(1) || sum["unhealthy"] != float64(0) {
		t.Fatalf("check_summary 不对: %v", res["check_summary"])
	}
	insts := statusInstances(t, out)
	if len(insts) != 1 {
		t.Fatalf("实例数不对: %d", len(insts))
	}
	chk, ok := insts[0]["check"].(map[string]any)
	if !ok || chk["ok"] != true {
		t.Fatalf("echo 实例应该连得上: %v", insts[0])
	}
	if _, has := chk["ms"]; !has {
		t.Errorf("check 应带 ms: %v", chk)
	}
}

// --check --instance 只查指定实例。
func TestStatusCheckInstanceFilter(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	for _, id := range []string{"a", "b"} {
		if out, code := runCLIStdin("", "--home", home, "login", id, "--plugin", "echo:echo"); code != 0 {
			t.Fatalf("login %s 失败(%d): %s", id, code, out)
		}
	}
	out, code := runCLIStdin("", "--home", home, "status", "--check", "--instance", "b")
	if code != 0 {
		t.Fatalf("status --check --instance 失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)
	sum, _ := res["check_summary"].(map[string]any)
	if sum["checked"] != float64(1) {
		t.Errorf("只该查 1 个实例: %v", sum)
	}
	for _, it := range statusInstances(t, out) {
		_, has := it["check"]
		if it["id"] == "b" && !has {
			t.Errorf("b 应该有 check: %v", it)
		}
		if it["id"] == "a" && has {
			t.Errorf("a 不该被查: %v", it)
		}
	}
}

// 连不上是数据：条目上 check.ok=false + code，汇总 unhealthy=1，且带 warning 点名。
// 用"登录后把插件二进制拿掉"制造真实的连接失败（PLUGIN_MISSING 一类），不 mock 驱动。
func TestStatusCheckReportsUnhealthy(t *testing.T) {
	home := newTestHome(t)
	bin := installPlugin(t, home, "echo")
	if out, code := runCLIStdin("", "--home", home, "login", "probe", "--plugin", "echo:echo"); code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	// 删掉插件二进制：实例还在 config 里，但拉起驱动会失败
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("找不到插件二进制: %v", err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatalf("删除插件失败: %v", err)
	}
	out, code := runCLIStdin("", "--home", home, "status", "--check")
	if code != 0 {
		t.Fatalf("连不上不该让 status 失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)
	sum, _ := res["check_summary"].(map[string]any)
	if sum["unhealthy"] != float64(1) || sum["checked"] != float64(1) {
		t.Fatalf("汇总不对: %v", sum)
	}
	insts := statusInstances(t, out)
	chk, ok := insts[0]["check"].(map[string]any)
	if !ok || chk["ok"] != false {
		t.Fatalf("应报连接失败: %v", insts[0])
	}
	if c, _ := chk["code"].(string); c == "" {
		t.Errorf("失败必须带机器可读 code: %v", chk)
	}
	warns := parseEnv(t, out)["warnings"].([]any)
	found := false
	for _, w := range warns {
		if s, _ := w.(string); strings.Contains(s, "连不上") && strings.Contains(s, "probe") {
			found = true
		}
	}
	if !found {
		t.Errorf("应有一条 warning 点名连不上的实例: %v", warns)
	}
}

// --check --instance 拼错 → UNKNOWN_INSTANCE/2，并带上可用实例清单（与能力命令同一口径）。
func TestStatusCheckUnknownInstance(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	if out, code := runCLIStdin("", "--home", home, "login", "probe", "--plugin", "echo:echo"); code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	out, code := runCLIStdin("", "--home", home, "status", "--check", "--instance", "probx")
	if code != 2 {
		t.Fatalf("应 exit 2，实得 %d: %s", code, out)
	}
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "UNKNOWN_INSTANCE" {
		t.Fatalf("code 不对: %v", errObj)
	}
	exp, _ := errObj["expected"].(map[string]any)
	list, _ := exp["instances"].([]any)
	if len(list) != 1 || list[0] != "probe" {
		t.Errorf("expected.instances 应给出可用实例: %v", exp)
	}
}
