package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/audit"
)

// blockAuditPath 把 <home>/audit.jsonl 变成一个目录：OpenFile 追加必失败，
// 模拟"磁盘满/权限异常/路径被占"这类审计不可写场景（不依赖 chmod，跨平台可跑）。
func blockAuditPath(t *testing.T, home string) string {
	t.Helper()
	auditPath := filepath.Join(home, "audit.jsonl")
	if err := os.MkdirAll(filepath.Join(auditPath, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	return auditPath
}

// TestAuditDegrade_InvokeSurvivesAndDoctorSeesIt 端到端验证"审计失败不阻断调用、
// 但降级必须可观测"（05 §4、09 §8.44）：
//
//  1. audit.jsonl 不可写时，db.query 仍返回 ok:true + 真实结果，退出码 0；
//  2. 同一次运行后 `loom doctor` 的 checks 里 audit 项 ok:false，detail 说明降级；
//  3. 审计路径没被悄悄替换（仍是那个目录）。
func TestAuditDegrade_InvokeSurvivesAndDoctorSeesIt(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-file 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "demo.db")
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	writeConfig(t, home, "version: 1\ninstances:\n  - id: demo\n    plugin: \"db:file\"\n    config:\n      dsn: '"+dsn+"'\n")
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}

	auditPath := blockAuditPath(t, home)

	// 1. 审计不可写不影响调用结果
	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "select 1 as n")
	if code != 0 {
		t.Fatalf("db.query exit=%d out=%s（审计不可写不得改变调用结果）", code, out)
	}
	env := parseEnv(t, out)
	if ok, _ := env["ok"].(bool); !ok {
		t.Fatalf("db.query ok=false: %s", out)
	}
	res, _ := env["result"].(map[string]any)
	if res == nil {
		t.Fatalf("db.query result 为空: %s", out)
	}
	if rc, _ := res["row_count"].(float64); rc != 1 {
		t.Fatalf("row_count=%v, want 1（out=%s）", res["row_count"], out)
	}

	// 2. doctor 必须把降级报出来（否则"可观测"只是文档承诺）
	dout, dcode := runCLI("--home", home, "doctor")
	if dcode != 0 {
		t.Fatalf("doctor exit=%d out=%s", dcode, dout)
	}
	denv := parseEnv(t, dout)
	dres, _ := denv["result"].(map[string]any)
	checks, _ := dres["checks"].([]any)
	var detail string
	found := false
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if m == nil || m["name"] != "audit" {
			continue
		}
		found = true
		if ok, _ := m["ok"].(bool); ok {
			t.Fatalf("audit check ok=true，但 audit.jsonl 是目录不可写: %+v", m)
		}
		detail, _ = m["detail"].(string)
	}
	if !found {
		t.Fatalf("doctor checks 缺少 audit 项: %s", dout)
	}
	if !strings.Contains(detail, "不可写") && !strings.Contains(detail, "降级") {
		t.Fatalf("audit check detail 未说明降级原因: %q", detail)
	}

	// 3. 审计路径没被替换成文件
	if st, err := os.Stat(auditPath); err != nil || !st.IsDir() {
		t.Fatalf("audit 路径被改动: err=%v isDir=%v", err, err == nil && st.IsDir())
	}
}

// TestDoctorAuditCheckOK 对照组：审计可写时 doctor 的 audit 项必须 ok=true，
// 并回带路径 —— 免得上面那条测试靠"永远 false"蒙混过关。
func TestDoctorAuditCheckOK(t *testing.T) {
	home := newTestHome(t)
	if _, err := audit.New(filepath.Join(home, "audit.jsonl")); err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	out, code := runCLI("--home", home, "doctor")
	if code != 0 {
		t.Fatalf("doctor exit=%d out=%s", code, out)
	}
	env := parseEnv(t, out)
	res, _ := env["result"].(map[string]any)
	checks, _ := res["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if m == nil || m["name"] != "audit" {
			continue
		}
		if ok, _ := m["ok"].(bool); !ok {
			t.Fatalf("audit check ok=false: %+v", m)
		}
		if p, _ := m["path"].(string); p == "" {
			t.Fatal("audit check 缺少 path")
		}
		return
	}
	t.Fatalf("doctor checks 缺少 audit 项: %s", out)
}
