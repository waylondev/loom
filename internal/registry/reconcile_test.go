package registry

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestReconcile 覆盖 index ↔ 目录 对账的四种正常态与一种噪声态（ADR-049）。
func TestReconcile(t *testing.T) {
	dir := t.TempDir()

	// 两个"插件二进制"（内容任意，哈希按真实文件算）
	writeFile := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		h, err := SHA256File(p)
		if err != nil {
			t.Fatalf("sha %s: %v", name, err)
		}
		return h
	}

	bin1 := BinaryName("db", "file")
	h1 := writeFile(bin1, "bin1")
	bin2 := BinaryName("mq", "kafka")
	h2 := writeFile(bin2, "bin2")
	// 噪声：插件目录里合法的非插件文件，不得被当成孤儿
	writeFile("README.md", "notes")
	writeFile("loom-plugin-db-file.exe.bak", "backup")

	t.Run("一致", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file":  {Kind: "db", Driver: "file", Binary: bin1, SHA256: h1},
			"mq:kafka": {Kind: "mq", Driver: "kafka", Binary: bin2, SHA256: h2},
		}}
		r := Reconcile(dir, idx)
		if !r.Consistent() {
			t.Fatalf("应一致，实际 missing=%v orphan=%v sha=%v", r.Missing, r.Orphan, r.SHA256Mismatch)
		}
		if r.Registered != 2 || r.OnDisk != 2 {
			t.Errorf("registered=%d on_disk=%d，期望 2/2", r.Registered, r.OnDisk)
		}
	})

	t.Run("登记了但盘上没有", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file":     {Kind: "db", Driver: "file", Binary: bin1, SHA256: h1},
			"cache:redis": {Kind: "cache", Driver: "redis", Binary: BinaryName("cache", "redis"), SHA256: "x"},
		}}
		r := Reconcile(dir, idx)
		if r.Consistent() {
			t.Fatal("缺文件时必须不一致")
		}
		if len(r.Missing) != 1 || !strings.Contains(r.Missing[0], "cache:redis") {
			t.Errorf("missing = %v", r.Missing)
		}
	})

	t.Run("盘上有但没登记", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file": {Kind: "db", Driver: "file", Binary: bin1, SHA256: h1},
		}}
		r := Reconcile(dir, idx)
		if len(r.Orphan) != 1 || r.Orphan[0] != bin2 {
			t.Errorf("orphan = %v（期望仅 %s；README/bak 不得计入）", r.Orphan, bin2)
		}
	})

	t.Run("哈希不符", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file":  {Kind: "db", Driver: "file", Binary: bin1, SHA256: "deadbeef" + strings.Repeat("0", 56)},
			"mq:kafka": {Kind: "mq", Driver: "kafka", Binary: bin2, SHA256: h2},
		}}
		r := Reconcile(dir, idx)
		if len(r.SHA256Mismatch) != 1 || !strings.Contains(r.SHA256Mismatch[0], bin1) {
			t.Errorf("sha256_mismatch = %v", r.SHA256Mismatch)
		}
		if !strings.Contains(r.SHA256Mismatch[0], "disk=") {
			t.Errorf("应带 disk= 实际值用于定位: %v", r.SHA256Mismatch[0])
		}
	})

	t.Run("未登记哈希不算不符", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file":  {Kind: "db", Driver: "file", Binary: bin1}, // SHA256 为空（旧条目）
			"mq:kafka": {Kind: "mq", Driver: "kafka", Binary: bin2, SHA256: h2},
		}}
		if r := Reconcile(dir, idx); !r.Consistent() {
			t.Errorf("空哈希应向下兼容，实际 %+v", r)
		}
	})

	t.Run("目录不存在", func(t *testing.T) {
		idx := &Index{Plugins: map[string]IndexEntry{
			"db:file": {Kind: "db", Driver: "file", Binary: bin1, SHA256: h1},
		}}
		r := Reconcile(filepath.Join(dir, "nope"), idx)
		if r.OnDisk != 0 || len(r.Missing) != 1 {
			t.Errorf("目录缺失时应全部落 Missing: %+v", r)
		}
	})

	t.Run("index 为空", func(t *testing.T) {
		r := Reconcile(dir, &Index{})
		if r.Registered != 0 || len(r.Orphan) != 2 {
			t.Errorf("空 index 时两个文件都应算 orphan: %+v", r)
		}
	})
}

// TestPluginFilePattern 断言命名规则：只认 registry.BinaryName 的产物。
func TestPluginFilePattern(t *testing.T) {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	ok := []string{"loom-plugin-db-file" + ext, "loom-plugin-mq-kafka" + ext, "loom-plugin-demo_mem-v2" + ext}
	bad := []string{"README.md", "loom-plugin-db-file.exe.bak", "loom-plugin-db-file"}
	if runtime.GOOS != "windows" {
		bad = bad[:2] // unix 上 "loom-plugin-db-file"（无后缀）是合法名
	}
	for _, n := range ok {
		if !pluginFilePattern.MatchString(n) {
			t.Errorf("%q 应被识别为插件二进制", n)
		}
	}
	for _, n := range bad {
		if runtime.GOOS != "windows" && n == "loom-plugin-db-file" {
			continue // unix 上无后缀才是合法名
		}
		if pluginFilePattern.MatchString(n) {
			t.Errorf("%q 不应被识别为插件二进制", n)
		}
	}
}
