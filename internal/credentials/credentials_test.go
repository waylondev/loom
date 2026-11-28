package credentials

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// ---- Parse ----

func TestParseValid(t *testing.T) {
	for _, raw := range []string{"env:PG_DSN", "file:/etc/secrets/pg", "keyring:prod"} {
		s, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q): %v", raw, err)
		}
		if s.Raw != raw {
			t.Errorf("RoundRaw mismatch: %q", s.Raw)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	for _, raw := range []string{"", "no-colon", "unknown:foo", "env:", "file:"} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) should fail", raw)
		}
	}
}

// ---- env: 解析 ----

func TestResolveEnv(t *testing.T) {
	t.Setenv("LOOM_TEST_CRED", "secret-value")
	v, err := Resolve(Source{Kind: "env", Ref: "LOOM_TEST_CRED"})
	if err != nil {
		t.Fatalf("resolve env: %v", err)
	}
	if v != "secret-value" {
		t.Errorf("got %q", v)
	}
	// 缺失 → fail
	if _, err := Resolve(Source{Kind: "env", Ref: "LOOM_TEST_CRED_MISSING"}); err == nil {
		t.Error("missing env must fail (fail-closed)")
	}
}

// ---- file: 解析与权限 ----

func TestResolveFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := Resolve(Source{Kind: "file", Ref: path})
	if err != nil {
		t.Fatalf("resolve file: %v", err)
	}
	if v != "file-secret" {
		t.Errorf("got %q (want file-secret)", v)
	}
	// 空文件 → 拒绝
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(Source{Kind: "file", Ref: empty}); err == nil {
		t.Error("empty file must fail")
	}
	// 目录 → 拒绝
	if _, err := Resolve(Source{Kind: "file", Ref: dir}); err == nil {
		t.Error("directory must fail")
	}
	// 非 0600（仅非 Windows）
	if runtime.GOOS != "windows" {
		loose := filepath.Join(dir, "loose")
		if err := os.WriteFile(loose, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Resolve(Source{Kind: "file", Ref: loose}); err == nil {
			t.Error("0644 file must fail under POSIX")
		}
	}
}

// ---- keyring: 默认构建拒绝 ----

func TestResolveKeyringDenied(t *testing.T) {
	_, err := Resolve(Source{Kind: "keyring", Ref: "prod"})
	if err == nil {
		t.Fatal("keyring must be denied in default build (ADR-003 no auto-downgrade)")
	}
}

// ---- ResolveAll 全有或全无 ----

func TestResolveAllFailClosed(t *testing.T) {
	t.Setenv("LOOM_TEST_DSN", "postgres://x")
	if _, err := ResolveAll(map[string]string{"dsn": "env:LOOM_TEST_DSN"}); err != nil {
		t.Fatalf("ResolveAll valid: %v", err)
	}
	// 一个坏源 → 整体失败
	_, err := ResolveAll(map[string]string{
		"dsn": "env:LOOM_TEST_DSN",
		"pwd": "env:LOOM_TEST_PWD_MISSING",
	})
	if err == nil {
		t.Error("ResolveAll must fail wholesale (fail-closed)")
	}
}
