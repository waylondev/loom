package audit

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWritable_DirOccupied 路径被目录占据 → 必须报错（New 看不出来的那种情况）。
func TestWritable_DirOccupied(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "audit.jsonl")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Writable(p); err == nil {
		t.Fatal("Writable(dir) = nil, want error")
	}
}

// TestWritable_OK 正常路径 → 通过，且不留下任何记录（文件存在但为空）。
func TestWritable_OK(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	if err := Writable(p); err != nil {
		t.Fatalf("Writable: %v", err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() != 0 {
		t.Fatalf("Writable 不应写入记录，size=%d", fi.Size())
	}
}
