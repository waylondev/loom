package registry

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakePluginSrc 是一个最小可执行"插件"：只支持 `validate`，输出固定 manifest，
// 并且每次被真正执行都在 sidecar 文件里追加一行（用来数真实进程启动次数）。
const fakePluginSrc = `package main

import (
	"fmt"
	"os"
)

const manifest = ` + "`" + `{
  "kind": "echo",
  "driver": "fake",
  "version": "0.1.0",
  "sdk_version": "0.2.0",
  "capabilities": ["echo.echo"]
}` + "`" + `

func main() {
	if len(os.Args) < 2 || os.Args[1] != "validate" {
		os.Exit(2)
	}
	if p := os.Getenv("LOOM_FAKE_MARKER"); p != "" {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			fmt.Fprintln(f, "spawn")
			f.Close()
		}
	}
	fmt.Print(manifest)
}
`

// buildFakePlugin 用本地 Go 工具链构建 fake 插件（仅 stdlib，无网络依赖）。
func buildFakePlugin(t *testing.T, dir string) string {
	t.Helper()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(fakePluginSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module fakeplugin\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, BinaryName("echo", "fake"))
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake plugin: %v\n%s", err, string(b))
	}
	return out
}

func countSpawns(t *testing.T, marker string) int {
	t.Helper()
	b, err := os.ReadFile(marker)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	n := 0
	for _, line := range splitLines(string(b)) {
		if line == "spawn" {
			n++
		}
	}
	return n
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// TestReadManifestCached_OneSpawnPerIdentity：同一二进制身份只真正执行一次
// `validate`（进程内 + 磁盘缓存都命中），返回值与真实读取一致。
func TestReadManifestCached_OneSpawnPerIdentity(t *testing.T) {
	dir := t.TempDir()
	bin := buildFakePlugin(t, dir)
	home := filepath.Join(dir, "home")
	marker := filepath.Join(dir, "spawns.txt")
	extra := []string{"LOOM_FAKE_MARKER=" + marker}

	// 进程内缓存是包级变量，测试间互不影响需要重置。
	manifestMemo = sync.Map{}

	m1, err := ReadManifestCached(home, bin, extra)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := countSpawns(t, marker); got != 1 {
		t.Fatalf("after first read spawns=%d, want 1", got)
	}
	if m1.Kind != "echo" || m1.Driver != "fake" || len(m1.Capabilities) != 1 {
		t.Fatalf("manifest mismatch: %+v", m1)
	}

	// 进程内命中：不再起进程。
	if _, err := ReadManifestCached(home, bin, extra); err != nil {
		t.Fatalf("second read: %v", err)
	}
	if got := countSpawns(t, marker); got != 1 {
		t.Fatalf("in-process cache miss: spawns=%d, want 1", got)
	}

	// 模拟"新进程"：清空进程内缓存，磁盘缓存应当命中。
	manifestMemo = sync.Map{}
	if _, err := ReadManifestCached(home, bin, extra); err != nil {
		t.Fatalf("third read (disk cache): %v", err)
	}
	if got := countSpawns(t, marker); got != 1 {
		t.Fatalf("disk cache miss: spawns=%d, want 1", got)
	}
	if _, err := os.Stat(ManifestCachePath(home, bin)); err != nil {
		t.Fatalf("cache file missing: %v", err)
	}
}

// TestReadManifestCached_InvalidatedByBinaryChange：二进制身份（mtime）变化后
// 缓存必须失效，重新执行 validate —— 插件升级/重编译不会被旧 manifest 顶替。
func TestReadManifestCached_InvalidatedByBinaryChange(t *testing.T) {
	dir := t.TempDir()
	bin := buildFakePlugin(t, dir)
	home := filepath.Join(dir, "home")
	marker := filepath.Join(dir, "spawns.txt")
	extra := []string{"LOOM_FAKE_MARKER=" + marker}

	manifestMemo = sync.Map{}
	if _, err := ReadManifestCached(home, bin, extra); err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := countSpawns(t, marker); got != 1 {
		t.Fatal("first read did not spawn")
	}

	// 触摸二进制（mtime 前进），模拟重编译。
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(bin, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifestCached(home, bin, extra); err != nil {
		t.Fatalf("read after touch: %v", err)
	}
	if got := countSpawns(t, marker); got != 2 {
		t.Fatalf("stale cache not invalidated: spawns=%d, want 2", got)
	}
}

// TestLoadManifestDisk_CorruptFallsBack：缓存文件损坏 → 回落真实 validate，不报错。
func TestLoadManifestDisk_CorruptFallsBack(t *testing.T) {
	dir := t.TempDir()
	bin := buildFakePlugin(t, dir)
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(filepath.Dir(ManifestCachePath(home, bin)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ManifestCachePath(home, bin), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestMemo = sync.Map{}
	m, err := ReadManifestCached(home, bin, nil)
	if err != nil {
		t.Fatalf("corrupt cache should fall back: %v", err)
	}
	if m.Kind != "echo" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	// 损坏的缓存应已被真实结果覆盖。
	b, err := os.ReadFile(ManifestCachePath(home, bin))
	if err != nil {
		t.Fatal(err)
	}
	var f manifestCacheFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("cache not rewritten: %v", err)
	}
}
