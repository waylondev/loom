package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/audit"
)

// TestAuditWiringWriteEvents 端到端验证写命令的审计接线（05 §4 触发点②）：
// db.write 落 write_invoke + write_result，且哈希链完整（audit verify 通过）。
func TestAuditWiringWriteEvents(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-file 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "demo.db")
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	writeConfig(t, home, "version: 1\ninstances:\n  - id: demo\n    plugin: \"db:file\"\n    config:\n      dsn: '"+dsn+"'\n")

	// 建库
	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}

	out, code := runCLI("--home", home, "db", "write", "--instance", "demo",
		"--sql", "CREATE TABLE t (id INTEGER, note TEXT)")
	if code != 0 {
		t.Fatalf("db.write exit=%d out=%s", code, out)
	}

	// 读审计文件，断言事件序列
	auditPath := filepath.Join(home, "audit.jsonl")
	recs := readAuditRecords(t, auditPath)
	if len(recs) != 2 {
		t.Fatalf("want 2 audit records, got %d: %+v", len(recs), recs)
	}
	if recs[0].Event != audit.EventWriteInvoke {
		t.Errorf("rec[0].event = %q, want write_invoke", recs[0].Event)
	}
	if recs[1].Event != audit.EventWriteResult {
		t.Errorf("rec[1].event = %q, want write_result", recs[1].Event)
	}
	if !strings.Contains(recs[0].Detail, "CREATE TABLE") {
		t.Errorf("write_invoke detail = %q, want SQL 摘要", recs[0].Detail)
	}

	// 哈希链完整
	st, err := audit.New(auditPath)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	if count, badLine, err := st.Verify(); err != nil {
		t.Fatalf("verify: %v (line %d)", err, badLine)
	} else if count != 2 {
		t.Errorf("verify count = %d, want 2", count)
	}
}

// TestAuditWiringCredentialLoad 验证凭据装载审计（05 §4 触发点①）：
// 带 credentials 的实例 → credential_load 记录键名，不含明文值。
func TestAuditWiringCredentialLoad(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-file 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "demo.db")
	dsn := strings.ReplaceAll(dbPath, `\`, `/`)
	writeConfig(t, home, `version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '`+dsn+`'
    credentials:
      dsn: "env:LOOM_TEST_AUDIT_DSN"
`)

	if b, err := execCommand(bin, "initdb", dbPath); err != nil {
		t.Fatalf("initdb: %v\n%s", err, b)
	}

	t.Setenv("LOOM_TEST_AUDIT_DSN", dsn)
	_, code := runCLI("--home", home, "db", "write", "--instance", "demo",
		"--sql", "CREATE TABLE t (id INTEGER)")
	if code != 0 {
		t.Fatalf("db.write exit=%d", code)
	}

	recs := readAuditRecords(t, filepath.Join(home, "audit.jsonl"))
	var sawCred bool
	for _, r := range recs {
		if r.Event == audit.EventCredentialLoad {
			sawCred = true
			if !strings.Contains(r.Detail, "dsn") {
				t.Errorf("credential_load detail = %q, want keys=dsn", r.Detail)
			}
			// 明文值绝不能出现在 detail
			if strings.Contains(r.Detail, dsn) {
				t.Errorf("credential_load detail 泄漏明文值: %q", r.Detail)
			}
		}
	}
	if !sawCred {
		t.Errorf("未见到 credential_load 事件：%+v", recs)
	}
}

// TestAuditWiringBoundaryDeny 验证边界拒绝审计（05 §4 触发点③）：
// file 越界 → boundary_deny 落盘。
func TestAuditWiringBoundaryDeny(t *testing.T) {
	home := newTestHome(t)
	// file 越界在 L2 本地校验（不依赖插件安装），无需构建插件
	writeConfig(t, home, `version: 1
instances:
  - id: up
    plugin: "file:sftp"
    config:
      root: "D:/nonexistent-root"
`)

	_, code := runCLI("--home", home, "file", "write", "--instance", "up",
		"--path", "../../etc/passwd", "--data", "x")
	if code == 0 {
		t.Fatal("file.write 越界应失败")
	}

	recs := readAuditRecords(t, filepath.Join(home, "audit.jsonl"))
	if len(recs) == 0 {
		t.Fatal("越界未落审计记录")
	}
	if recs[0].Event != audit.EventBoundaryDeny {
		t.Errorf("rec[0].event = %q, want boundary_deny", recs[0].Event)
	}
	if !strings.Contains(recs[0].Detail, "../../etc/passwd") {
		t.Errorf("boundary_deny detail = %q, want 含目标路径", recs[0].Detail)
	}
}

// readAuditRecords 逐行解析审计文件为记录切片（顺序）。
func readAuditRecords(t *testing.T, path string) []audit.Record {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	var out []audit.Record
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r audit.Record
		if err := jsonUnmarshal([]byte(line), &r); err != nil {
			t.Fatalf("audit line not JSON: %q: %v", line, err)
		}
		out = append(out, r)
	}
	return out
}

// TestAuditWiringReadEvents 验证非写调用的审计（05 §4 触发点④，ADR-054）：
// db.query 落 invoke + invoke_result，结果事件带 duration_ms 与 exit_code。
func TestAuditWiringReadEvents(t *testing.T) {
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

	out, code := runCLI("--home", home, "db", "query", "--instance", "demo", "--sql", "SELECT 1 AS one")
	if code != 0 {
		t.Fatalf("db.query exit=%d out=%s", code, out)
	}

	recs := readAuditRecords(t, filepath.Join(home, "audit.jsonl"))
	if len(recs) < 2 {
		t.Fatalf("want >=2 audit records, got %d: %+v", len(recs), recs)
	}
	inv, res := recs[0], recs[1]
	if inv.Event != audit.EventInvoke {
		t.Errorf("rec[0].event = %q, want invoke", inv.Event)
	}
	if res.Event != audit.EventInvokeResult {
		t.Errorf("rec[1].event = %q, want invoke_result", res.Event)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Errorf("invoke_result exit_code = %v, want 0", res.ExitCode)
	}
	if res.DurationMS == nil || *res.DurationMS < 0 {
		t.Errorf("invoke_result duration_ms = %v, want >=0", res.DurationMS)
	}
	if !strings.Contains(inv.Detail, "SELECT 1") {
		t.Errorf("invoke detail = %q, want SQL 摘要", inv.Detail)
	}

	st, err := audit.New(filepath.Join(home, "audit.jsonl"))
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	if _, _, err := st.Verify(); err != nil {
		t.Fatalf("verify: %v", err)
	}
}
