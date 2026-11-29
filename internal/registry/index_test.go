package registry

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIndexRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.json")

	// 首次（文件不存在）→ 空 Index
	idx, err := LoadIndex(path)
	if err != nil {
		t.Fatalf("LoadIndex (missing): %v", err)
	}
	if len(idx.Plugins) != 0 {
		t.Fatalf("expected empty index, got %d", len(idx.Plugins))
	}

	idx.Plugins["db:file"] = IndexEntry{
		Kind: "db", Driver: "file", Binary: "loom-plugin-db-file",
		Version: "0.1.0", SDKVersion: "0.1.0", SHA256: "abc", InstalledAt: "2026-11-29T00:00:00Z",
	}
	if err := SaveIndex(path, idx); err != nil {
		t.Fatalf("SaveIndex: %v", err)
	}

	got, err := LoadIndex(path)
	if err != nil {
		t.Fatalf("LoadIndex (roundtrip): %v", err)
	}
	e, ok := got.Plugins["db:file"]
	if !ok || e.SHA256 != "abc" || e.Kind != "db" {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
}

func TestSHA256File(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := SHA256File(p)
	if err != nil {
		t.Fatalf("SHA256File: %v", err)
	}
	// sha256("hello") = 2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824
	want := "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if sum != want {
		t.Fatalf("sha256 mismatch: got %s want %s", sum, want)
	}
}

func TestVerifySHA256(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 匹配 → 通过
	if err := VerifySHA256(p, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"); err != nil {
		t.Fatalf("VerifySHA256 match: %v", err)
	}
	// 篡改 → 拒绝
	if err := os.WriteFile(p, []byte("world"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifySHA256(p, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"); err == nil {
		t.Fatal("expected integrity mismatch error")
	}
	// 空登记值 → 不校验（向后兼容）
	if err := VerifySHA256(p, ""); err != nil {
		t.Fatalf("VerifySHA256 empty expected should pass: %v", err)
	}
}
