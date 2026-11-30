package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/waylondev/loom/internal/audit"
)

// TestAuditExportByteIdentical ：导出是"整链逐字节副本"，副本能在原路径之外重放校验。
//
// 这条盯的是"导出"的定义：不裁剪、不过滤、不重写 hash。若哪天有人给 export 加时间窗过滤，
// 副本会因 prev_hash 断链而无法 verify——这里的断言会先红。
func TestAuditExportByteIdentical(t *testing.T) {
	home := t.TempDir()
	auditPath := filepath.Join(home, "audit.jsonl")
	st, err := audit.New(auditPath)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	st.Log(audit.EventWriteInvoke, "app", "db-file", "db.write", "t1")
	st.Log(audit.EventWriteResult, "app", "db-file", "db.write", "t2")

	dst := filepath.Join(t.TempDir(), "export.jsonl")
	out, code := runCLI("--home", home, "audit", "export", "--out", dst)
	if code != 0 {
		t.Fatalf("audit export exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	res, _ := m["result"].(map[string]any)
	if res["records"].(float64) != 2 {
		t.Errorf("records=%v (want 2)", res["records"])
	}
	if res["chain_valid"] != true {
		t.Errorf("chain_valid=%v (want true)", res["chain_valid"])
	}

	srcBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read src: %v", err)
	}
	dstBytes, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(srcBytes) != string(dstBytes) {
		t.Errorf("导出不是逐字节副本：src=%d bytes dst=%d bytes", len(srcBytes), len(dstBytes))
	}
	// 副本自带链，能在原路径之外 verify（这是交给外部留存的前提）
	st2, err := audit.New(dst)
	if err != nil {
		t.Fatalf("audit.New(dst): %v", err)
	}
	if n, _, verr := st2.Verify(); verr != nil || n != 2 {
		t.Fatalf("副本链校验失败: n=%d err=%v", n, verr)
	}
	// Windows 上 chmod 不落到文件模式（Go 的 os.Chmod 只保证只读位），故权限只在 POSIX 断言
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(dst); err == nil && fi.Mode().Perm() != 0o600 {
			t.Errorf("导出副本权限=%o（want 0600）", fi.Mode().Perm())
		}
	}
}

// TestAuditExportMissingSource ：没有审计文件时导出空副本，而不是报错——"没有记录"也是可导出的状态。
func TestAuditExportMissingSource(t *testing.T) {
	home := t.TempDir()
	dst := filepath.Join(t.TempDir(), "empty.jsonl")
	out, code := runCLI("--home", home, "audit", "export", "--out", dst)
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	m := parseEnv(t, out)
	res, _ := m["result"].(map[string]any)
	if res["records"].(float64) != 0 || res["bytes"].(float64) != 0 {
		t.Errorf("空链导出应为 0 记录 0 字节: %v", res)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("空副本也应落盘: %v", err)
	}
}

// TestAuditExportRejectsSelf ：导出目标不得是审计文件本身（否则会自己覆盖自己）。
func TestAuditExportRejectsSelf(t *testing.T) {
	home := t.TempDir()
	auditPath := filepath.Join(home, "audit.jsonl")
	st, err := audit.New(auditPath)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	st.Log(audit.EventInvoke, "app", "db-file", "db.query", "q")

	out, code := runCLI("--home", home, "audit", "export", "--out", auditPath)
	if code == 0 {
		t.Fatalf("导出到自身应失败，实际 exit=0: %s", out)
	}
	if b, err := os.ReadFile(auditPath); err != nil || len(b) == 0 {
		t.Errorf("审计文件被破坏: len=%d err=%v", len(b), err)
	}
}

// TestAuditExportRequiresOut ：--out 缺失是用法错误（不是通用错误）。
func TestAuditExportRequiresOut(t *testing.T) {
	home := t.TempDir()
	out, code := runCLI("--home", home, "audit", "export")
	m := parseEnv(t, out)
	if code == 0 {
		t.Fatalf("缺 --out 应失败: %s", out)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "USAGE" {
		t.Errorf("error.code=%v (want USAGE)", errObj["code"])
	}
}
