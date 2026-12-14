package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// doctorCheck 取出 doctor 信封里指定名字的检查项。
func doctorCheck(t *testing.T, home, name string) map[string]any {
	t.Helper()
	out, code := runCLI("--home", home, "doctor")
	if code != 0 {
		t.Fatalf("doctor exit=%d out=%s", code, out)
	}
	res, _ := parseEnv(t, out)["result"].(map[string]any)
	checks, _ := res["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if m != nil && m["name"] == name {
			return m
		}
	}
	return nil
}

// TestDoctorPluginNotExecutable 05/06 §3：插件二进制缺 +x 时 doctor 必须报出来。
//
// 修复前：doctor 只 Stat 文件存在性 → 该项 ok:true，而 `loom status` 是
// `manifest invalid: fork/exec …: permission denied`，调用每次都失败。
func TestDoctorPluginNotExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 无 +x 权限位语义")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o644); err != nil { // 0o644 = 不可执行
		t.Fatal(err)
	}
	writeConfig(t, home, "version: 1\ninstances:\n  a:\n    plugin: \"db:file\"\n")

	m := doctorCheck(t, home, "instance_binary:a")
	if m == nil {
		t.Fatal("doctor 缺 instance_binary:a 检查项")
	}
	if ok, _ := m["ok"].(bool); ok {
		t.Fatalf("不可执行的插件被判为 ok: %v", m)
	}
	detail, _ := m["detail"].(string)
	if !strings.Contains(detail, "not executable") {
		t.Fatalf("detail 应说明不可执行: %q", detail)
	}

	// 对照组：chmod +x 后必须回到 ok:true（否则这条检查会误伤正常安装）
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if m = doctorCheck(t, home, "instance_binary:a"); m == nil {
		t.Fatal("chmod 后 doctor 缺 instance_binary:a 检查项")
	} else if ok, _ := m["ok"].(bool); !ok {
		t.Fatalf("可执行插件应 ok:true: %v", m)
	}
}

// TestDoctorCredentialsUnresolved 05 §3：凭据引用取不到时 doctor 必须报出来，
// 而不是等真调用时报 CREDENTIAL_NOT_FOUND；detail 只报引用名，不回显值。
func TestDoctorCredentialsUnresolved(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, `version: 1
instances:
  a:
    plugin: "db:file"
    credentials:
      dsn: "env:LOOM_DOCTOR_TEST_MISSING"
`)
	const secret = "postgres://u:p@localhost/db"
	// 故意让 env 里存在一个**同名但不同大写的**无关变量，确认没被误判；真实引用缺失
	t.Setenv("LOOM_DOCTOR_TEST_OTHER", secret)

	m := doctorCheck(t, home, "credentials:a")
	if m == nil {
		t.Fatal("doctor 缺 credentials:a 检查项")
	}
	if ok, _ := m["ok"].(bool); ok {
		t.Fatalf("缺失的凭据引用被判为 ok: %v", m)
	}
	detail, _ := m["detail"].(string)
	if !strings.Contains(detail, "dsn") {
		t.Fatalf("detail 应点出是哪条引用: %q", detail)
	}
	if strings.Contains(detail, secret) {
		t.Fatalf("detail 泄露了凭据值: %q", detail)
	}

	// 对照组：把引用指向已存在的变量 → ok:true，且 detail 不出现值
	t.Setenv("LOOM_DOCTOR_TEST_PRESENT", secret)
	writeConfig(t, home, `version: 1
instances:
  a:
    plugin: "db:file"
    credentials:
      dsn: "env:LOOM_DOCTOR_TEST_PRESENT"
`)
	m = doctorCheck(t, home, "credentials:a")
	if ok, _ := m["ok"].(bool); !ok {
		t.Fatalf("可解析的凭据应 ok:true: %v", m)
	}
	if d, _ := m["detail"].(string); strings.Contains(d, secret) {
		t.Fatalf("detail 泄露了凭据值: %q", d)
	}
}

// TestDoctorAuditChainInvalid doctor 必须把"链断了"纳入判定（ADR-121）。
//
// 修复前：doctor 的 audit 项只算配对，于是链断、`audit verify` 全线 GENERIC 的 home
// 在 doctor 里仍是 ok:true——自检说好、校验说坏。
func TestDoctorAuditChainInvalid(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances:\n")
	path := filepath.Join(home, "audit.jsonl")
	// 一条结构合法、hash 对不上的记录：模拟断链 home
	bad := `{"version":1,"time":"2026-12-14T00:00:00Z","event":"invoke","instance":"a","plugin":"db-file","command":"db.query","detail":"x","hash":"deadbeef","prev_hash":""}` + "\n"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}

	m := doctorCheck(t, home, "audit")
	if m == nil {
		t.Fatal("doctor 必须给出 audit 检查项")
	}
	if ok, _ := m["ok"].(bool); ok {
		t.Fatalf("断链 home 上 doctor audit 必须 ok:false，got %v", m)
	}
	detail, _ := m["detail"].(string)
	if !strings.Contains(detail, "审计链损坏") {
		t.Fatalf("detail 应说明链损坏，got %q", detail)
	}
	chain, _ := m["chain"].(map[string]any)
	if chain == nil || chain["valid"] != false {
		t.Fatalf("chain.valid 应为 false，got %v", chain)
	}
}
